package federationapi_test

import (
	"crypto/ed25519"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

const gateAttachment = `{"origin":"01ARZ3NDEKTSV4RRFFQ69G5FAV","docbank_version":"6f1c2e8a-2222-4222-8222-222222222222","name":"file.pdf","size":12,"media_type":"application/pdf"}`

// Origin-bearing data must stop at every transport, including retained offers
// and cached checkpoints, while legacy references still work without headers.
func TestDocbankOriginTransportFence(t *testing.T) {
	for _, mode := range []string{"legacy", "origin", "checklist"} {
		t.Run(mode, func(t *testing.T) {
			marked := mode == "origin"
			store := daemontest.OpenReplicaServiceStore(t)
			f := daemontest.NewProjectAccessFixture(t, store)
			ctx := t.Context()
			_, err := store.EnableProjectFederation(ctx, f.Private.ID, "admin")
			require.NoError(t, err)
			public, private, err := ed25519.GenerateKey(nil)
			require.NoError(t, err)
			signer := db.RootAttributionSigner{AuthorityUID: store.InstanceUID(), PrivateKey: private}
			require.NoError(t, store.PinRootAuthority(ctx, db.RootKeyPin{ProjectUID: f.Private.UID, AuthorityUID: store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}))
			server := testenv.NewServer(httpd.Config{DB: store, RootSigning: httpd.NewRootSigning(signer), Auth: config.AuthConfig{Token: "bootstrap-test-token", RequireTokenIdentity: true}})
			t.Cleanup(func() { require.NoError(t, server.Close()) })
			endpoint := httptest.NewServer(server.Handler())
			t.Cleanup(endpoint.Close)
			f.Server = endpoint
			parent, err := store.ResolveAPIToken(ctx, "member-test-token")
			require.NoError(t, err)
			grant, err := store.CreateRelayEnrollment(ctx, db.CreateRelayEnrollmentParams{ProjectID: f.Private.ID, ParentTokenID: parent.ID, SpokeInstanceUID: "00000000000000000000000006", ProtocolVersion: 1, Token: "docbank-gate-test-token", ServeDownstream: true}) //nolint:gosec // G101: synthetic enrollment credential for an isolated test daemon.
			require.NoError(t, err)
			_, err = store.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{ProjectID: &f.Private.ID, SpokeInstanceUID: "00000000000000000000000007", Token: "docbank-direct-gate-fixture-token", Capabilities: "pull", Actor: "member"}) //nolint:gosec // G101: synthetic enrollment credential for an isolated test daemon.
			require.NoError(t, err)
			directHeaders := daemontest.Bearer("docbank-direct-gate-fixture-token")
			headers := daemontest.Bearer(grant.Token)
			aware := daemontest.Bearer(grant.Token)
			aware[db.EventFeaturesHeader] = db.SupportedEventFeatures
			if mode == "checklist" {
				const skipped = `[{"id":"01ARZ3NDEKTSV4RRFFQ69G5FAV","text":"Review","done":false,"skipped":true}]`
				const pending = `[{"id":"01ARZ3NDEKTSV4RRFFQ69G5FAV","text":"Review","done":false}]`
				for _, raw := range []string{skipped, pending} {
					_, err = store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{IssueID: f.Issue.ID, Actor: "member", Patch: map[string]jsontext.Value{"checklist": jsontext.Value(raw)}})
					require.NoError(t, err)
				}
				old := strings.ReplaceAll(db.SupportedEventFeatures, ","+db.ChecklistSkipEventFeature, "")
				headers[db.EventFeaturesHeader] = old
				directHeaders[db.EventFeaturesHeader] = old
				base := daemontest.ProjectPath(f.Private.ID) + "/federation"
				get := func(path string, h map[string]string, want int) {
					t.Helper()
					status, _, raw := f.Request(t, http.MethodGet, base+path, "", nil, h)
					require.Equal(t, want, status, string(raw))
				}
				get("/metadata", directHeaders, http.StatusConflict)
				get("/events?after_id=0&limit=1024", directHeaders, http.StatusConflict)
				progress := func() [2]int64 {
					t.Helper()
					var result [2]int64
					require.NoError(t, store.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM federation_relay_outbox WHERE binding_uid=? AND stream='events' AND emitted=1), COALESCE((SELECT MAX(emitted_through) FROM federation_relay_cursors WHERE binding_uid=? AND stream='events'),0)`, grant.Enrollment.RelayBindingUID, grant.Enrollment.RelayBindingUID).Scan(&result[0], &result[1]))
					return result
				}
				before := progress()
				for range 2 {
					get("/relay?stream=events&limit=1024", headers, http.StatusConflict)
					require.Equal(t, before, progress())
				}
				get("/relay?stream=events&limit=1024", aware, http.StatusOK)
				get("/relay/reset", headers, http.StatusConflict)
				get("/relay/reset", aware, http.StatusOK)
				get("/relay/reset", headers, http.StatusConflict)
				return
			}
			ref := gateAttachment
			if !marked {
				ref = strings.ReplaceAll(ref, `"origin":"01ARZ3NDEKTSV4RRFFQ69G5FAV",`, "")
			}
			_, err = store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{IssueID: f.Issue.ID, Actor: "member", Patch: map[string]jsontext.Value{"attachment.id": []byte(ref)}})
			require.NoError(t, err)
			want := http.StatusOK
			if marked {
				want = http.StatusConflict
			}
			// Metadata carries no issue data; the page and relay checks fence events.
			status, _, raw := f.Request(t, http.MethodGet, daemontest.ProjectPath(f.Private.ID)+"/federation/metadata", "", nil, headers)
			assert.Equal(t, http.StatusOK, status, string(raw))
			base := daemontest.ProjectPath(f.Private.ID) + "/federation/relay"
			for range 2 {
				status, _, raw = f.Request(t, http.MethodGet, base+"?stream=events&limit=1024", "", nil, headers)
				assert.Equal(t, want, status, string(raw))
			}
			status, _, raw = f.Request(t, http.MethodGet, base+"?stream=events&limit=1024", "", nil, aware)
			require.Equal(t, http.StatusOK, status, string(raw))
			var offered db.RelayBatch
			require.NoError(t, json.Unmarshal(raw, &offered))
			require.NotEmpty(t, offered.Envelopes)
			// A current-state scan must not substitute for page history checks.
			_, closeEvents, changed, err := store.CloseIssueGuarded(ctx, db.CloseIssueParams{IssueID: f.Issue.ID, Reason: "done", Actor: "member", Message: "Documented completed work", Evidence: []db.Evidence{{Type: "attachment", AttachmentID: "id"}}})
			require.NoError(t, err)
			require.True(t, changed)
			_, err = store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{IssueID: f.Issue.ID, Actor: "member", Patch: map[string]jsontext.Value{"attachment.id": nil}})
			require.NoError(t, err)
			status, _, raw = f.Request(t, http.MethodGet, daemontest.ProjectPath(f.Private.ID)+"/federation/events?after_id=0&limit=1024", "", nil, directHeaders)
			assert.Equal(t, want, status, string(raw))
			for _, event := range closeEvents {
				if event.Type == "issue.closed" {
					status, _, raw = f.Request(t, http.MethodGet, daemontest.ProjectPath(f.Private.ID)+"/federation/events?after_id="+fmt.Sprint(event.ID-1)+"&limit=1", "", nil, directHeaders)
					assert.Equal(t, want, status, "frozen close descriptor must remain fenced: %s", raw)
				}
			}
			// Reset bodies include retained source history as encoded byte slices.
			for range 2 {
				status, _, raw = f.Request(t, http.MethodGet, base+"/reset", "", nil, headers)
				assert.Equal(t, want, status, string(raw))
			}
			status, _, raw = f.Request(t, http.MethodGet, base+"/reset", "", nil, aware)
			require.Equal(t, http.StatusOK, status, string(raw))
		})
	}
}
