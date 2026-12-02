package federation_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
)

// A timed claim on an issue just created behind relays must reach the root
// that decides the assignment, without waiting for the background sync.
func TestRelayTimedClaimOnNewLeafIssue(t *testing.T) {
	for _, tc := range []struct {
		backend string
		relays  int
	}{{"sqlite", 1}, {"sqlite", 2}, {"postgres", 1}} {
		t.Run(fmt.Sprintf("%s-%d-relays", tc.backend, tc.relays), func(t *testing.T) {
			root, _, leaf := newRelayTimedClaimChain(t, tc.backend, tc.relays)
			issue, _, err := leaf.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: leaf.project.ID, Author: leaf.account, Title: "new issue"})
			require.NoError(t, err)
			status, raw := relayTimedClaim(t, leaf, issue.UID)
			require.Equal(t, http.StatusOK, status, raw)
			requireRootTimedAssignment(t, root, issue.UID)
		})
	}
}

// The leaf syncs only after the relay reports the issue missing, retries the
// claim once, and reports a failed delivery instead of the stale miss.
func TestRelayTimedClaimSyncOutcomes(t *testing.T) {
	errSync := errors.New("later sync step failed")
	for _, mode := range []string{"existing", "fails-after-delivery", "fails", "changed-route"} {
		t.Run(mode, func(t *testing.T) {
			root, relay, leaf := newRelayTimedClaimChain(t, "sqlite", 1)
			var syncs, strayClaims atomic.Int32
			stray := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				strayClaims.Add(1)
				http.Error(w, "unexpected", http.StatusTeapot)
			}))
			t.Cleanup(stray.Close)
			serveRelayTimedClaimLeaf(t, leaf, func(ctx context.Context, binding db.FederationBinding, credential config.FederationCredential) error {
				syncs.Add(1)
				switch mode {
				case "fails":
					return errSync
				case "changed-route":
					_, err := leaf.store.RebindFederationBinding(ctx, db.RebindFederationBindingParams{ProjectID: binding.ProjectID, ExpectedHubURL: binding.HubURL, HubProjectID: binding.HubProjectID, HubProjectUID: binding.HubProjectUID, TargetHubURL: stray.URL})
					require.NoError(t, err)
					return nil
				}
				if err := federation.SyncFederationOnce(ctx, leaf.store, binding, credential, leaf.credentials); err != nil {
					return err
				}
				return errSync
			})
			title := "new issue"
			var issueUID string
			if mode == "existing" {
				existing, _, err := root.store.CreateIssue(db.WithRootAttribution(t.Context(), root.signer, root.account), db.CreateIssueParams{ProjectID: root.project.ID, Author: root.account, Title: title})
				require.NoError(t, err)
				for _, node := range []*relayMatrixNode{relay, leaf} {
					syncRelayMatrixNode(t, node)
				}
				issueUID = existing.UID
			} else {
				created, _, err := leaf.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: leaf.project.ID, Author: leaf.account, Title: title})
				require.NoError(t, err)
				issueUID = created.UID
			}
			status, raw := relayTimedClaim(t, leaf, issueUID)
			switch mode {
			case "existing":
				require.Equal(t, http.StatusOK, status, raw)
				require.Zero(t, syncs.Load(), "a claim on a delivered issue does not sync")
				requireRootTimedAssignment(t, root, issueUID)
			case "fails-after-delivery":
				require.Equal(t, http.StatusOK, status, raw)
				require.Equal(t, int32(1), syncs.Load())
				requireRootTimedAssignment(t, root, issueUID)
			default:
				require.Equal(t, http.StatusServiceUnavailable, status, raw)
				require.Contains(t, raw, "federation_offline")
				require.Equal(t, int32(1), syncs.Load())
				require.Zero(t, strayClaims.Load(), "the retry never follows a changed route")
			}
		})
	}
}

func relayTimedClaim(t *testing.T, node *relayMatrixNode, issueUID string) (int, string) {
	t.Helper()
	path := fmt.Sprintf("%s/api/v1/projects/%d/issues/%s/actions/claim", node.http.URL, node.project.ID, issueUID)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, path, bytes.NewBufferString(`{"if_unowned":true,"ttl_seconds":7200}`))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+node.userToken)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	return resp.StatusCode, string(raw)
}

func requireRootTimedAssignment(t *testing.T, root *relayMatrixNode, issueUID string) {
	t.Helper()
	issue, err := root.store.IssueByUID(t.Context(), issueUID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.NotNil(t, issue.Owner)
	require.NotNil(t, issue.AssignmentExpiresOn, "the root holds a timed assignment")
}

// serveRelayTimedClaimLeaf restarts the leaf daemon with a wrapped sync hook.
func serveRelayTimedClaimLeaf(t *testing.T, node *relayMatrixNode, syncOnce func(context.Context, db.FederationBinding, config.FederationCredential) error) {
	t.Helper()
	server := daemon.NewServer(daemon.ServerConfig{FederationSyncOnce: syncOnce, DB: node.store, FederationCredentials: node.credentials, RootSigning: daemon.NewRootSigning(node.signer), Auth: config.AuthConfig{Token: "bootstrap-test-token", RequireTokenIdentity: true}})
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	handler := server.Handler()
	node.handler.Store(&handler)
}

// newRelayTimedClaimChain builds root <- relay(s) <- leaf, each hop synced
// once, and returns the root, the leaf's relay and the leaf.
func newRelayTimedClaimChain(t *testing.T, backend string, relays int) (*relayMatrixNode, *relayMatrixNode, *relayMatrixNode) {
	t.Helper()
	root := newRelayMatrixNode(t, backend, "company-member")
	project, err := root.store.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	root.project = project
	_, err = root.store.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
	require.NoError(t, err)
	public := root.signer.PrivateKey.Public().(ed25519.PublicKey)
	require.NoError(t, root.store.PinRootAuthority(t.Context(), db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: root.store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}))
	upstream := root
	for i := range relays {
		relay := newRelayMatrixNode(t, backend, fmt.Sprintf("relay-member-%d", i))
		enrollRelayMatrixReplica(t, upstream, relay, fmt.Sprintf("relay-project-%d", i), true)
		syncRelayMatrixNode(t, relay)
		upstream = relay
	}
	leaf := newRelayMatrixNode(t, backend, "leaf-member")
	enrollRelayMatrixReplica(t, upstream, leaf, "leaf-project", false)
	syncRelayMatrixNode(t, leaf)
	return root, upstream, leaf
}
