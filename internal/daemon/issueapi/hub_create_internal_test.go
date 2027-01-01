package issueapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/uid"
)

func TestHubCreateGrantDefaultDeny(t *testing.T) {
	p, err := uid.New()
	require.NoError(t, err)
	other, err := uid.New()
	require.NoError(t, err)
	grants := []config.KeyedCreateGrant{{ProjectUID: p, EnrollmentID: 7}}
	require.False(t, rootAllows(nil, p, 7))
	require.False(t, rootAllows(grants, other, 7))
	require.False(t, rootAllows(grants, p, 8))
	require.False(t, rootAllows(grants, p, 0))
	require.True(t, rootAllows(grants, p, 7))
}

func TestHubCreateOriginalTarget(t *testing.T) {
	p, err := uid.New()
	require.NoError(t, err)
	b := db.FederationBinding{ProjectID: 2, Role: db.FederationRoleSpoke, Enabled: true, PushEnabled: true, HubURL: "https://hub.example/team", HubProjectID: 8, HubProjectUID: p, Actor: "tester"}
	c := config.FederationCredential{HubURL: b.HubURL, HubProjectID: 8, Token: "synthetic", Capabilities: "pull,push", Actor: b.Actor}
	_, ok := pinnedKeyedTarget(b, c)
	require.True(t, ok)
	for _, change := range []func(*config.FederationCredential){
		func(c *config.FederationCredential) { c.HubURL = "https://other.example/team" },
		func(c *config.FederationCredential) { c.HubURL = "https://hub.example/other" },
		func(c *config.FederationCredential) { c.HubProjectID++ },
		func(c *config.FederationCredential) { c.Actor = "other" },
		func(c *config.FederationCredential) { c.LeavePending = true },
		func(c *config.FederationCredential) { c.RelayEnrollmentPending = true },
		func(c *config.FederationCredential) { c.Capabilities = "pull" },
		func(c *config.FederationCredential) { c.AllowInsecure = true },
	} {
		candidate := c
		change(&candidate)
		_, ok := pinnedKeyedTarget(b, candidate)
		require.False(t, ok)
	}
}

func TestHubCreateProofRequiresCompletedStatus(t *testing.T) {
	now := time.Now()
	later := now.Add(time.Second)
	require.False(t, completedAttempt(nil, nil))
	require.False(t, completedAttempt(&now, nil))
	require.False(t, completedAttempt(&later, &now))
	require.True(t, completedAttempt(&now, &later))
}

func TestHubCreateUnknownStatusNeverSyncs(t *testing.T) {
	ctx := t.Context()
	store, err := sqlitestore.Open(ctx, t.TempDir()+"/fixture.db")
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	p, err := store.CreateProject(ctx, "inventory")
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: p.ID, Role: db.FederationRoleSpoke, HubProjectID: 1, HubProjectUID: p.UID, HubURL: "https://hub.example", Enabled: true, PushEnabled: true, Actor: "tester", ReplayHorizonEventID: 1, PullCursorEventID: 1})
	require.NoError(t, err)
	var calls atomic.Int32
	cfg := httpd.Config{DB: store}
	cfg.FederationPushPending = func(context.Context, db.FederationBinding, config.FederationCredential) error {
		calls.Add(1)
		return nil
	}
	cfg.FederationPullOnce = cfg.FederationPushPending
	cfg.FederationWake = func() { calls.Add(1) }
	cfg.FederationWakeProject = func(int64) { calls.Add(1) }
	cfg.KeyedCreateClient = func(context.Context, config.FederationCredential) (*http.Client, error) {
		calls.Add(1)
		return nil, errUnproven
	}
	_, _, err = dispatchKeyedCreate(ctx, cfg, p, "tester", api.KeyedIssue{Key: "inventory-1", Title: "Prepare inventory"})
	var refusal *api.APIError
	require.ErrorAs(t, err, &refusal)
	require.Equal(t, "hub_create_not_sent", refusal.Code)
	require.Zero(t, calls.Load())
	issues, err := store.ListIssues(ctx, db.ListIssuesParams{ProjectID: p.ID})
	require.NoError(t, err)
	require.Empty(t, issues)
}

func TestHubCreateRedirectIsNotFollowed(t *testing.T) {
	var calls atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	t.Cleanup(sink.Close)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, sink.URL, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(origin.Close)
	client := *origin.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, origin.URL, nil)
	require.NoError(t, err)
	status, _, err := keyedExchange(&client, req)
	require.NoError(t, err)
	require.Equal(t, http.StatusTemporaryRedirect, status)
	require.Zero(t, calls.Load())
}
