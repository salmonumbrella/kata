package daemon_test

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestCronOccurrences(t *testing.T) {
	ctx := t.Context()
	var now time.Time
	env := testenv.New(t, testenv.WithAuthToken("tok"), func(c *daemon.ServerConfig) {
		c.UIClock = func() time.Time { return now }
	})
	p := seedProject(t, env, "example-project")
	other := seedProject(t, env, "other-project")
	def := cronHTTPDefinition(t)
	def.Trigger = cron.Trigger{Kind: "cron", Cron: "*/5 * * * *", Timezone: "UTC"}
	def.GraceSeconds, def.Action.Prompt = 60, "private prompt"
	job, _, err := env.DB.PutCronJob(ctx, db.PutCronJob{ProjectID: p.ID, Name: "Check", Actor: "worker", Definition: def})
	require.NoError(t, err)
	first := job.UpdatedAt.Truncate(time.Hour).Add(time.Hour)
	second := first.Add(5 * time.Minute)
	now = first.Add(10 * time.Minute)
	run := cronHTTPUID(t)
	_, err = env.DB.ObserveCronRun(ctx, db.ObserveCronRun{
		ProjectID: p.ID, UID: run, Actor: "worker", JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID,
		Status: "succeeded", OccurrenceKey: new(second.Format(time.RFC3339)),
		Summary: cron.Summary{Version: 1, Trigger: "scheduled", Message: "private output", LogRef: "https://logs.example/trace"},
	})
	require.NoError(t, err)
	path := fmt.Sprintf("/api/v1/projects/%d/cron/jobs/%s/occurrences", p.ID, strings.ToLower(job.UID))
	query := "?since=" + first.Format(time.RFC3339) + "&until=" + now.Format(time.RFC3339)
	before, err := env.DB.MaxEventID(ctx)
	require.NoError(t, err)
	code, raw := cronHTTP(t, env, http.MethodGet, path+query, nil)
	require.Equalf(t, 200, code, "%s", raw)
	var got cron.OccurrenceReport
	require.NoError(t, json.Unmarshal(raw, &got))
	require.Equal(t, now, got.AsOf)
	require.Equal(t, job.DefinitionEventUID, got.DefinitionEventUID)
	require.Equal(t, "complete", got.Coverage)
	require.Len(t, got.Slots, 2)
	require.Equal(t, "unreported", got.Slots[0].State)
	require.Empty(t, got.Slots[0].Attempts)
	require.Equal(t, first.Add(time.Minute), got.Slots[0].Deadline)
	require.Equal(t, "reported", got.Slots[1].State)
	require.Equal(t, run, got.Slots[1].Attempts[0].UID)
	for _, excluded := range []string{"private prompt", "private output", "logs.example", "occurrence_key"} {
		require.NotContains(t, string(raw), excluded)
	}
	foreign := fmt.Sprintf("/api/v1/projects/%d/cron/jobs/%s/occurrences", other.ID, job.UID)
	code, raw = cronHTTP(t, env, http.MethodGet, foreign+query, nil)
	require.Equalf(t, 404, code, "%s", raw)
	require.NotContains(t, string(raw), run)
	for _, invalid := range []string{
		"", "?since=" + first.Format(time.RFC3339), "?until=" + now.Format(time.RFC3339),
		"?since=yesterday&until=" + now.Format(time.RFC3339),
		query + "&since=" + first.Format(time.RFC3339),
		"?since=" + first.Add(-24*time.Hour).Format(time.RFC3339) + "&until=" + now.Format(time.RFC3339),
		"?since=" + first.Format(time.RFC3339) + "&until=" + now.Add(time.Nanosecond).Format(time.RFC3339Nano),
	} {
		code, raw = cronHTTP(t, env, http.MethodGet, path+invalid, nil)
		require.Containsf(t, []int{400, 422}, code, "%s %s", invalid, raw)
	}
	after, err := env.DB.MaxEventID(ctx)
	require.NoError(t, err)
	require.Equal(t, before, after)

	host := &capabilitiesReadHost{projectID: p.ID}
	server := daemon.NewServer(daemon.ServerConfig{DB: env.DB, HostAccess: host, UIClock: func() time.Time { return now }})
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	for route, want := range map[string]int{path: 200, foreign: 404} {
		principal := daemon.Principal{Kind: daemon.PrincipalHost, Actor: "reader", Subject: "reader"}
		req := httptest.NewRequestWithContext(daemon.WithPrincipal(ctx, principal), http.MethodGet, route+query, nil)
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, req)
		require.Equalf(t, want, rec.Code, "%s", rec.Body.String())
	}
	require.Len(t, host.calls, 2)
	require.False(t, host.calls[0].Policy.Mutation)
}

func TestCronOccurrencesAndCronAttentionRejectIssueCredential(t *testing.T) {
	ctx := t.Context()
	env := testenv.New(t, testenv.WithRequireTokenIdentity())
	project, err := env.DB.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	root, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Author: "operator", Title: "Inspect"})
	require.NoError(t, err)
	job, _, err := env.DB.PutCronJob(ctx, db.PutCronJob{ProjectID: project.ID, Actor: "operator", Name: "Check", Definition: cronHTTPDefinition(t)})
	require.NoError(t, err)
	_, _, err = env.DB.CreateAPIToken(ctx, db.CreateAPITokenParams{PlaintextToken: "scoped-reader-token", Actor: "reader", AdminActor: db.BootstrapActor,
		Scope: &db.APITokenScope{Kind: db.APITokenScopeIssueSubtree, ProjectUID: project.UID, RootIssueUID: root.UID}, ExpiresAt: new(job.CreatedAt.Add(time.Hour))})
	require.NoError(t, err)
	path := fmt.Sprintf("/api/v1/projects/%d/cron/jobs", project.ID)
	for _, suffix := range []string{"/" + job.UID + "/occurrences?", "?include=attention&"} {
		res, raw := envDoRaw(t, env, http.MethodGet, path+suffix+"since=2025-01-01T00:00:00Z&until=2025-01-01T01:00:00Z", nil, map[string]string{"Authorization": "Bearer scoped-reader-token"})
		require.Equalf(t, 403, res.StatusCode, "%s", raw)
		require.NotContains(t, string(raw), job.UID)
	}
}
