package issueapi

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/db/pgstore/pgstoretest"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/projectscope"
	"go.kenn.io/kata/internal/uid"
)

func keyedR3Store(t *testing.T, backend string) db.Storage {
	t.Helper()
	var store db.Storage
	var err error
	if backend == "sqlite" {
		store, err = sqlitestore.Open(t.Context(), t.TempDir()+"/receipt.db")
	} else {
		dsn, cleanup := pgstoretest.NewDatabase(t, t.Context())
		t.Cleanup(cleanup)
		store, err = pgstore.Open(t.Context(), dsn)
	}
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	return store
}

func keyedR3Backends(t *testing.T, check func(*testing.T, string)) {
	t.Helper()
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			if backend == "postgres" && testing.Short() {
				t.Skip("requires isolated PostgreSQL fixture")
			}
			check(t, backend)
		})
	}
}

func TestHubCreateR3PushCompletion(t *testing.T) {
	at := time.UnixMilli(1700000000000)
	later := at.Add(time.Millisecond)
	require.False(t, completedPush(nil, &later))
	require.False(t, completedPush(&at, nil))
	require.False(t, completedPush(&at, &at))
	require.False(t, completedPush(&later, &at))
	require.True(t, completedPush(&at, &later))
	require.True(t, completedAttempt(&at, &at))
}

// The real store supplies proof and transaction fencing. Inject a missing
// lookup after successful proof to model an independently lost receipt.
type keyedR3DecisionStore struct {
	db.Storage
	keyedProofStore
	proofSince  time.Time
	lookupSince time.Time
	lose        bool
	writes      int
	nonOwner    bool
}

func (s *keyedR3DecisionStore) BeginKeyedRead(ctx context.Context) (*sql.Tx, error) {
	s.nonOwner = !httpd.ProjectOwnerAuthority(ctx)
	return s.keyedProofStore.BeginKeyedRead(ctx)
}

func (s *keyedR3DecisionStore) KeyedCreateReceiptSet(ctx context.Context, tx db.Transaction, id int64, key string, since time.Time) (int64, string, error) {
	s.proofSince = since
	return s.keyedProofStore.KeyedCreateReceiptSet(ctx, tx, id, key, since)
}

func (s *keyedR3DecisionStore) LookupIdempotency(ctx context.Context, id int64, key string, since time.Time) (*db.IdempotencyMatch, error) {
	s.lookupSince = since
	if s.lose {
		return s.Storage.LookupIdempotency(ctx, id, key, since.Add(8*24*time.Hour))
	}
	return s.Storage.LookupIdempotency(ctx, id, key, since)
}

func (s *keyedR3DecisionStore) CreateIssue(ctx context.Context, p db.CreateIssueParams) (db.Issue, db.Event, error) {
	s.writes++
	return s.Storage.CreateIssue(ctx, p)
}

// A root-only fixture must never ask a filesystem credential provider for data.
type keyedR3NoCredentials struct {
	config.FederationCredentialStore
}

func TestHubCreateR3NonOwnerAndRequiredReuse(t *testing.T) {
	keyedR3Backends(t, func(t *testing.T, backend string) {
		ctx := t.Context()
		base := keyedR3Store(t, backend)
		proof, ok := base.(keyedProofStore)
		require.True(t, ok)
		store := &keyedR3DecisionStore{Storage: base, keyedProofStore: proof}
		project, err := base.CreateProject(ctx, "inventory")
		require.NoError(t, err)
		other, err := base.CreateProject(ctx, "other")
		require.NoError(t, err)
		_, err = base.EnableProjectFederation(ctx, project.ID, "tester")
		require.NoError(t, err)
		spoke, err := uid.New()
		require.NoError(t, err)
		grant, err := base.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{ProjectID: &project.ID, SpokeInstanceUID: spoke, Actor: "tester", Capabilities: "pull,push"})
		require.NoError(t, err)
		draft := api.KeyedIssue{Key: "inventory-r3", Title: "Prepare inventory"}
		fp := db.Fingerprint(draft.Title, "", nil, nil, nil, nil, nil)
		_, event, err := base.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: draft.Title, Author: "tester", IdempotencyKey: draft.Key, IdempotencyFingerprint: fp})
		require.NoError(t, err)
		cfg := httpd.Config{DB: store, FederationCredentials: keyedR3NoCredentials{}, KeyedCreateGrants: []config.KeyedCreateGrant{{ProjectUID: project.UID, EnrollmentID: grant.Enrollment.ID}}}
		srv := httpd.New(cfg, Register)
		t.Cleanup(func() { require.NoError(t, srv.Close()) })
		prefix := fmt.Sprintf("/api/v1/projects/%d/federation/", project.ID)
		request := func(method, suffix, scope string, body []byte) *httptest.ResponseRecorder {
			t.Helper()
			req := httptest.NewRequestWithContext(ctx, method, prefix+suffix, bytes.NewReader(body))
			req.RemoteAddr = "192.0.2.10:1234"
			req.Header.Set("Authorization", "Bearer "+grant.Token)
			if scope != "" {
				req.Header.Set(projectscope.Header, fmt.Sprintf(`["%s"]`, scope))
			}
			if body != nil {
				req.Header.Set("Content-Type", "application/json")
			}
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, req)
			return w
		}
		probe := "keyed-create?receipt=" + event.UID
		denied := request(http.MethodGet, probe, other.UID, nil)
		require.NotEqual(t, http.StatusOK, denied.Code)
		get := request(http.MethodGet, probe, project.UID, nil)
		require.Equal(t, http.StatusOK, get.Code)
		require.True(t, store.nonOwner)
		var a api.KeyedCreateAuthority
		require.NoError(t, json.Unmarshal(get.Body.Bytes(), &a))
		require.Equal(t, event.UID, a.PriorEventUID)
		require.Equal(t, event.ContentHash, a.PriorHash)
		body, err := json.Marshal(api.FederatedCreateBody{Expected: a, Issue: draft})
		require.NoError(t, err)
		store.lose = true
		failed := request(http.MethodPost, "issues:create-keyed", project.UID, body)
		require.Equal(t, http.StatusForbidden, failed.Code)
		var refusal api.ErrorEnvelope
		require.NoError(t, json.Unmarshal(failed.Body.Bytes(), &refusal))
		require.Equal(t, "hub_create_denied", refusal.Error.Code)
		require.False(t, store.proofSince.IsZero())
		require.True(t, store.proofSince.Equal(store.lookupSince))
		require.Zero(t, store.writes)
		store.lose = false
		replay := request(http.MethodPost, "issues:create-keyed", project.UID, body)
		require.Equal(t, http.StatusOK, replay.Code)
		var receipt api.FederatedCreateReceipt
		require.NoError(t, json.Unmarshal(replay.Body.Bytes(), &receipt))
		require.Equal(t, a.Identity(), receipt.Authority)
		require.Equal(t, event.UID, receipt.EventUID)
		require.NotNil(t, receipt.Reused)
		require.True(t, *receipt.Reused)
		require.Zero(t, store.writes)
		var wire struct {
			Authority map[string]any `json:"authority"`
		}
		require.NoError(t, json.Unmarshal(replay.Body.Bytes(), &wire))
		for _, field := range []string{"project_id", "enrollment_id", "horizon", "prior_event_uid", "prior_hash"} {
			require.NotContains(t, wire.Authority, field)
		}
		_, _, err = base.SetProjectAccessPolicy(ctx, db.ProjectAccessPolicy{ProjectUID: project.UID, Visibility: "teams"}, "admin")
		require.NoError(t, err)
		require.NotEqual(t, http.StatusOK, request(http.MethodGet, probe, project.UID, nil).Code)
		require.NotEqual(t, http.StatusOK, request(http.MethodPost, "issues:create-keyed", project.UID, body).Code)
		require.Zero(t, store.writes)
	})
}

func TestHubCreateR3ReceiptOrders(t *testing.T) {
	keyedR3Backends(t, func(t *testing.T, backend string) {
		ctx := t.Context()
		root := keyedR3Store(t, backend)
		spoke := keyedR3Store(t, backend)
		p, err := root.CreateProject(ctx, "inventory")
		require.NoError(t, err)
		local, err := spoke.CreateProjectWithUID(ctx, p.Name, p.UID)
		require.NoError(t, err)
		_, err = spoke.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: local.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: p.ID, HubProjectUID: p.UID, Actor: "tester", Enabled: true, PushEnabled: true, ReplayHorizonEventID: 1, PullCursorEventID: 1})
		require.NoError(t, err)
		b, err := spoke.FederationBindingByProject(ctx, local.ID)
		require.NoError(t, err)
		draft := api.KeyedIssue{Key: "inventory-r3", Title: "Prepare inventory"}
		fp := db.Fingerprint(draft.Title, "", nil, nil, nil, nil, nil)
		create := func() db.Event {
			t.Helper()
			_, event, err := root.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Author: "tester", Title: draft.Title, IdempotencyKey: draft.Key, IdempotencyFingerprint: fp})
			require.NoError(t, err)
			inserted, err := spoke.InsertRemoteEvent(ctx, local.ID, db.RemoteEventFromStored(event))
			require.NoError(t, err)
			require.True(t, inserted)
			require.NoError(t, spoke.MaterializeFederatedProject(ctx, local.ID))
			return event
		}
		reused := true
		receipt := func(e db.Event) api.FederatedCreateReceipt {
			t.Helper()
			require.NotNil(t, e.IssueUID)
			return api.FederatedCreateReceipt{Authority: api.KeyedCreateIdentity{Version: 1, ProjectUID: p.UID, RootUID: root.InstanceUID(), SpokeUID: spoke.InstanceUID(), Actor: "tester"}, IssueUID: *e.IssueUID, EventUID: e.UID, Fingerprint: fp, ContentHash: e.ContentHash, Reused: &reused}
		}
		first := receipt(create())
		out := localKeyedReceipt(ctx, spoke, b, draft, first)
		require.NotNil(t, out)
		require.Equal(t, first.IssueUID, out.Body.Issue.UID)
		require.NotNil(t, out.Body.OriginalEvent)
		require.Equal(t, first.EventUID, out.Body.OriginalEvent.UID)
		for _, change := range []func(*api.FederatedCreateReceipt){
			func(r *api.FederatedCreateReceipt) { r.ContentHash = "invalid" },
			func(r *api.FederatedCreateReceipt) { r.Fingerprint = "invalid" },
			func(r *api.FederatedCreateReceipt) { r.IssueUID = p.UID },
			func(r *api.FederatedCreateReceipt) { r.EventUID = p.UID },
			func(r *api.FederatedCreateReceipt) { r.Authority.ProjectUID = root.InstanceUID() },
			func(r *api.FederatedCreateReceipt) { r.Authority.RootUID = spoke.InstanceUID() },
		} {
			bad := first
			change(&bad)
			require.Nil(t, localKeyedReceipt(ctx, spoke, b, draft, bad))
		}
		second := receipt(create())
		require.NotEqual(t, first.IssueUID, second.IssueUID)
		require.Nil(t, localKeyedReceipt(ctx, spoke, b, draft, first), "expected event is older")
		require.Nil(t, localKeyedReceipt(ctx, spoke, b, draft, second), "expected event is newer")
	})
}

type keyedR3Host struct{ revoked bool }

func (h *keyedR3Host) Authorize(context.Context, httpd.HostAccessRequest) (httpd.HostAccessDecision, error) {
	return httpd.HostAccessDecision{Revalidate: func(context.Context) error {
		if h.revoked {
			return httpd.ErrHostAccessDenied
		}
		return nil
	}}, nil
}

func TestHubCreateR3DisclosureRechecks(t *testing.T) {
	store := keyedR3Store(t, "sqlite")
	ctx := t.Context()
	p, err := store.CreateProject(ctx, "inventory")
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: p.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: 9, HubProjectUID: p.UID, Actor: "tester", Enabled: true, PushEnabled: true, ReplayHorizonEventID: 1, PullCursorEventID: 1})
	require.NoError(t, err)
	b, err := store.FederationBindingByProject(ctx, p.ID)
	require.NoError(t, err)
	revision, err := store.ProjectAccessRevision(ctx)
	require.NoError(t, err)
	decision := &httpd.ProjectAccessDecision{Store: store, Actor: "tester", ProjectUIDs: []string{p.UID}, PolicyRevision: revision}
	ctx = context.WithValue(ctx, httpd.ProjectAccessContextKey{}, decision)
	ctx = db.WithAuthorizedProjects(ctx, []string{p.UID})
	host := &keyedR3Host{}
	ctx = context.WithValue(ctx, httpd.HostAccessStateContextKey{}, &httpd.HostAccessState{Controller: host})
	ctx, err = httpd.AuthorizeHostProjectScope(ctx, []int64{p.ID}, nil, false)
	require.NoError(t, err)
	cfg := httpd.Config{DB: store, HostAccess: host}
	reused := true
	issueUID, err := uid.New()
	require.NoError(t, err)
	eventUID, err := uid.New()
	require.NoError(t, err)
	r := api.FederatedCreateReceipt{Authority: api.KeyedCreateIdentity{Version: 1, ProjectUID: p.UID, SpokeUID: store.InstanceUID(), Actor: "tester"}, IssueUID: issueUID, EventUID: eventUID, Reused: &reused}
	out := &api.MutationResponse{}
	out.Body.Issue = db.Issue{UID: issueUID, ProjectID: p.ID, ProjectUID: p.UID}
	got, err := releaseKeyedReceipt(ctx, cfg, b, r, out)
	require.NoError(t, err)
	require.Same(t, out, got)
	_, err = releaseKeyedReceipt(ctx, cfg, b, r, nil)
	var pending *api.APIError
	require.ErrorAs(t, err, &pending)
	require.Equal(t, "hub_create_pending", pending.Code)
	refuse := func() {
		t.Helper()
		for _, candidate := range []*api.MutationResponse{nil, out} {
			got, err := releaseKeyedReceipt(ctx, cfg, b, r, candidate)
			require.Nil(t, got)
			var e *api.APIError
			require.ErrorAs(t, err, &e)
			require.Equal(t, "create_outcome_unknown", e.Code)
			wire, err := json.Marshal(e)
			require.NoError(t, err)
			require.NotContains(t, string(wire), issueUID)
			require.NotContains(t, string(wire), eventUID)
		}
	}
	host.revoked = true
	refuse()
	host.revoked = false
	_, _, err = store.SetProjectAccessPolicy(t.Context(), db.ProjectAccessPolicy{ProjectUID: p.UID, Visibility: "teams"}, "admin")
	require.NoError(t, err)
	refuse()
}

func TestHubCreateR3HistoryAndTimestamps(t *testing.T) {
	keyedR3Backends(t, func(t *testing.T, backend string) {
		store := keyedR3Store(t, backend)
		ctx := t.Context()
		p, err := store.CreateProject(ctx, "inventory")
		require.NoError(t, err)
		b, err := store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: p.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: 9, HubProjectUID: p.UID, Actor: "tester", Enabled: true, PushEnabled: true, ReplayHorizonEventID: 1, PullCursorEventID: 1})
		require.NoError(t, err)
		at := time.UnixMilli(1700000000000)
		require.NoError(t, store.RecordFederationSyncPullStarted(ctx, p.ID, at))
		require.NoError(t, store.RecordFederationSyncPullSuccess(ctx, p.ID, at.Add(time.Second)))
		require.NoError(t, store.RecordFederationSyncPushStarted(ctx, p.ID, at))
		require.NoError(t, store.RecordFederationSyncPushSuccess(ctx, p.ID, at))
		check := func() error {
			_, err := spokeProof(ctx, store, b, "inventory-r3", "", time.Now().Add(-idempotencyWindow))
			return err
		}
		require.ErrorIs(t, check(), errKeyedUnsettled)
		require.NoError(t, store.RecordFederationSyncPushSuccess(ctx, p.ID, at.Add(time.Millisecond)))
		require.NoError(t, check())
		_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Author: "tester", Title: "Offline inventory"})
		require.NoError(t, err)
		require.ErrorIs(t, check(), errKeyedHistory)
		require.NoError(t, store.RecordFederationSyncPushSuccess(ctx, p.ID, at.Add(time.Hour)))
		require.ErrorIs(t, check(), errKeyedHistory)
		for _, cause := range []error{errKeyedHistory, errKeyedUnsettled, errUnproven} {
			var refusal *api.APIError
			require.True(t, errors.As(keyedRefusal(cause), &refusal))
			require.Equal(t, "hub_create_not_sent", refusal.Code)
		}
	})
}
