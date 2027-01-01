package storetest

import (
	"context"
	"encoding/json/v2"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/federation/federationtest"
)

const (
	keyedCreateKey   = "synthetic-report-01"
	keyedCreateTitle = "Prepare the weekly inventory report"
	keyedCreateBody  = "Summarize the synthetic inventory counts."
	keyedCreateActor = "tester"
)

type keyedCreateNode struct {
	store       db.Storage
	project     db.Project
	server      *httptest.Server
	credentials *daemontest.ReplicaCredentialStore
}

func newKeyedCreateNode(t *testing.T, backend string) *keyedCreateNode {
	t.Helper()
	n := &keyedCreateNode{
		store:       federationtest.OpenRelayMatrixStore(t, backend, false),
		credentials: daemontest.NewReplicaCredentialStore(),
	}
	cfg := httpd.Config{DB: n.store, FederationCredentials: n.credentials}
	cfg.FederationHubClient = federation.CredentialHTTPClient
	cfg.FederationPushPending = federation.DirectSpokePushPending(n.store, cfg.Publish().Events, n.credentials)
	cfg.FederationPullOnce = func(ctx context.Context, b db.FederationBinding, c config.FederationCredential) error {
		return federation.SyncFederationPullOnlyOnce(ctx, n.store, b, c, n.credentials)
	}
	n.server = daemontest.StartTestServer(t, cfg)
	return n
}

func newKeyedCreateFixture(t *testing.T, backend string) (hub, a, b *keyedCreateNode) {
	t.Helper()
	t.Setenv("KATA_HOME", t.TempDir())
	t.Setenv("KATA_AUTH_TOKEN", "")
	t.Setenv("KATA_TRUST_PRIVATE_NETWORK", "")
	ctx := t.Context()
	hub = newKeyedCreateNode(t, backend)
	project, err := hub.store.CreateProject(ctx, "inventory")
	require.NoError(t, err)
	hub.project = project
	root, err := hub.store.EnableProjectFederation(ctx, project.ID, keyedCreateActor)
	require.NoError(t, err)
	require.Positive(t, root.ReplayHorizonEventID)

	join := func() *keyedCreateNode {
		t.Helper()
		n := newKeyedCreateNode(t, backend)
		grant, err := hub.store.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
			SpokeInstanceUID: n.store.InstanceUID(),
			ProjectID:        &project.ID, Capabilities: "pull,push", Actor: keyedCreateActor,
		})
		require.NoError(t, err)
		local, err := n.store.CreateProjectWithUID(ctx, project.Name, project.UID)
		require.NoError(t, err)
		n.project = local
		binding, err := n.store.UpsertFederationBinding(ctx, db.FederationBinding{
			ProjectID: local.ID, Role: db.FederationRoleSpoke,
			HubURL: hub.server.URL, HubProjectID: project.ID, HubProjectUID: project.UID,
			ReplayHorizonEventID: root.ReplayHorizonEventID,
			PullCursorEventID:    root.ReplayHorizonEventID - 1,
			Actor:                keyedCreateActor, Enabled: true, PushEnabled: true,
		})
		require.NoError(t, err)
		require.True(t, binding.IsDirectSpoke())
		n.credentials.Put(local.UID, config.FederationCredential{
			HubURL: hub.server.URL, HubProjectID: project.ID,
			Token: grant.Token, Actor: keyedCreateActor, Capabilities: "pull,push",
		})
		n.syncOnce(t)
		return n
	}
	a, b = join(), join()
	require.NotEqual(t, a.store.InstanceUID(), b.store.InstanceUID())
	require.NotEqual(t, hub.store.InstanceUID(), a.store.InstanceUID())
	require.NotEqual(t, hub.store.InstanceUID(), b.store.InstanceUID())
	return hub, a, b
}

func (n *keyedCreateNode) syncOnce(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	binding, err := n.store.FederationBindingByProject(ctx, n.project.ID)
	require.NoError(t, err)
	credential, found, err := n.credentials.FederationCredential(ctx, n.project.UID)
	require.NoError(t, err)
	require.True(t, found)
	require.NoError(t, federation.SyncFederationOnce(ctx, n.store, binding, credential, n.credentials))
}

func keyedCreateInput() api.CreateIssueRequest {
	var in api.CreateIssueRequest
	in.IdempotencyKey = keyedCreateKey
	in.Body.Actor = keyedCreateActor
	in.Body.Title = keyedCreateTitle
	in.Body.Body = keyedCreateBody
	return in
}

func (n *keyedCreateNode) ordinary(t *testing.T, in api.CreateIssueRequest) daemontest.HTTPResp {
	t.Helper()
	return daemontest.PostWithHeader(t, n.server, daemontest.IssuesURL(n.project.ID),
		map[string]string{"Idempotency-Key": in.IdempotencyKey}, in.Body)
}

func keyedCreateResult(t *testing.T, response daemontest.HTTPResp) api.MutationResponse {
	t.Helper()
	daemontest.RequireOK(t, response)
	var result api.MutationResponse
	require.NoError(t, json.Unmarshal(response.Body, &result.Body))
	require.NotEmpty(t, result.Body.Issue.UID)
	return result
}

func (n *keyedCreateNode) requireCreates(t *testing.T, want ...db.Event) {
	t.Helper()
	ctx := t.Context()
	issues, err := n.store.ListIssues(ctx, db.ListIssuesParams{ProjectID: n.project.ID})
	require.NoError(t, err)
	require.Len(t, issues, len(want))
	events, err := n.store.EventsAfter(ctx, db.EventsAfterParams{
		ProjectID: n.project.ID, Types: []string{"issue.created"}, Limit: 10,
	})
	require.NoError(t, err)
	require.Len(t, events, len(want))
	got := make(map[string]db.Event, len(events))
	for _, event := range events {
		got[event.UID] = event
	}
	for _, original := range want {
		require.NotNil(t, original.IssueUID)
		event, found := got[original.UID]
		require.True(t, found)
		require.Equal(t, original.IssueUID, event.IssueUID)
		require.Equal(t, original.OriginInstanceUID, event.OriginInstanceUID)
		require.Equal(t, original.ContentHash, event.ContentHash)
		require.Equal(t, original.Payload, event.Payload)
		issue, err := n.store.IssueByUID(ctx, *original.IssueUID, db.IncludeDeletedNo)
		require.NoError(t, err)
		require.Equal(t, n.project.ID, issue.ProjectID)
		require.Equal(t, keyedCreateTitle, issue.Title)
		require.Equal(t, keyedCreateBody, issue.Body)
	}
}

func (n *keyedCreateNode) requireReceipt(t *testing.T, original db.Event) {
	t.Helper()
	require.NotNil(t, original.IssueUID)
	receipt, err := n.store.LookupIdempotency(t.Context(), n.project.ID, keyedCreateKey, time.Now().Add(-time.Hour))
	require.NoError(t, err)
	require.NotNil(t, receipt)
	require.Equal(t, *original.IssueUID, receipt.IssueUID)
	require.Equal(t, original.UID, receipt.Event.UID)
	require.Equal(t, original.ContentHash, receipt.Event.ContentHash)
	require.Equal(t, original.Payload, receipt.Event.Payload)
	require.Equal(t, db.Fingerprint(keyedCreateTitle, keyedCreateBody, nil, nil, nil, nil, nil), receipt.Fingerprint)
	current, err := n.store.IssueByUID(t.Context(), receipt.IssueUID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, current.ID, receipt.IssueID)
	require.Equal(t, current.ShortID, receipt.IssueShortID)
}

func TestFederationKeyedCreate(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			if backend == "postgres" && testing.Short() {
				t.Skip("requires PostgreSQL")
			}
			t.Run("offline", func(t *testing.T) {
				hub, a, b := newKeyedCreateFixture(t, backend)
				in := keyedCreateInput()
				hub.requireCreates(t)
				a.requireCreates(t)
				b.requireCreates(t)

				// No runner is started. Both ordinary creates finish before either push.
				left := keyedCreateResult(t, a.ordinary(t, in))
				right := keyedCreateResult(t, b.ordinary(t, in))
				for _, result := range []api.MutationResponse{left, right} {
					require.True(t, result.Body.Changed)
					require.False(t, result.Body.Reused)
					require.NotNil(t, result.Body.Event)
					require.Equal(t, "issue.created", result.Body.Event.Type)
					require.Nil(t, result.Body.OriginalEvent)
				}
				require.NotEqual(t, left.Body.Issue.UID, right.Body.Issue.UID)
				le, re := *left.Body.Event, *right.Body.Event
				require.NotEqual(t, le.UID, re.UID)
				require.Equal(t, a.store.InstanceUID(), le.OriginInstanceUID)
				require.Equal(t, b.store.InstanceUID(), re.OriginInstanceUID)
				hub.requireCreates(t)
				a.requireCreates(t, le)
				b.requireCreates(t, re)
				a.requireReceipt(t, le)
				b.requireReceipt(t, re)

				a.syncOnce(t)
				b.syncOnce(t)
				a.syncOnce(t)
				for _, n := range []*keyedCreateNode{hub, a, b} {
					n.requireCreates(t, le, re)
				}
			})

			t.Run("root_control", func(t *testing.T) {
				hub, a, b := newKeyedCreateFixture(t, backend)
				in := keyedCreateInput()
				first := keyedCreateResult(t, hub.ordinary(t, in))
				require.True(t, first.Body.Changed)
				require.NotNil(t, first.Body.Event)
				original := *first.Body.Event
				require.Equal(t, hub.store.InstanceUID(), original.OriginInstanceUID)
				a.syncOnce(t)
				b.syncOnce(t)
				for _, n := range []*keyedCreateNode{hub, a, b} {
					n.requireCreates(t, original)
					n.requireReceipt(t, original)
				}

				path := daemontest.IssueURLRef(hub.project.ID, first.Body.Issue.UID, "actions/claim")
				claim := func(actor string) daemontest.HTTPResp {
					t.Helper()
					return daemontest.PostWithHeader(t, hub.server, path, nil,
						map[string]any{"actor": actor, "if_unowned": true, "ttl_seconds": 300})
				}
				winner := claim("worker-a")
				daemontest.RequireOK(t, winner)
				var granted api.ClaimResponse
				require.NoError(t, json.Unmarshal(winner.Body, &granted.Body))
				require.True(t, granted.Body.Changed)
				loser := claim("worker-b")
				daemontest.AssertAPIError(t, loser.Status, loser.Body, 409, "already_claimed")

				changed := in
				changed.Body.Title = "Prepare the monthly inventory report"
				mismatch := hub.ordinary(t, changed)
				daemontest.AssertAPIError(t, mismatch.Status, mismatch.Body, 409, "idempotency_mismatch")

				replay := keyedCreateResult(t, hub.ordinary(t, in))
				require.False(t, replay.Body.Changed)
				require.True(t, replay.Body.Reused)
				require.Nil(t, replay.Body.Event)
				require.NotNil(t, replay.Body.OriginalEvent)
				require.Equal(t, original.UID, replay.Body.OriginalEvent.UID)
				require.Equal(t, first.Body.Issue.UID, replay.Body.Issue.UID)
				require.NotNil(t, replay.Body.Issue.Owner)
				require.Equal(t, "worker-a", *replay.Body.Issue.Owner)
				require.Greater(t, replay.Body.Issue.Revision, first.Body.Issue.Revision)

				a.syncOnce(t)
				b.syncOnce(t)
				for _, n := range []*keyedCreateNode{hub, a, b} {
					n.requireCreates(t, original)
					n.requireReceipt(t, original)
					current, err := n.store.IssueByUID(t.Context(), first.Body.Issue.UID, db.IncludeDeletedNo)
					require.NoError(t, err)
					require.NotNil(t, current.Owner)
					require.Equal(t, "worker-a", *current.Owner)
					assignments, err := n.store.EventsAfter(t.Context(), db.EventsAfterParams{
						ProjectID: n.project.ID, IssueUID: current.UID, Types: []string{"issue.assigned"}, Limit: 2,
					})
					require.NoError(t, err)
					require.Len(t, assignments, 1)
				}
			})
		})
	}
}
