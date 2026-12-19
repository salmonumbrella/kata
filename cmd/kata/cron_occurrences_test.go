package main

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"slices"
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
	env := testenv.New(t, func(cfg *daemon.ServerConfig) { cfg.UIClock = func() time.Time { return now } })
	project, err := env.DB.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	def := cronCLIJob(t).Definition.Native()
	def.Enabled, def.GraceSeconds = true, 60
	def.Trigger = cron.Trigger{Kind: "cron", Cron: "*/5 * * * *", Timezone: "UTC"}
	job, _, err := env.DB.PutCronJob(ctx, db.PutCronJob{ProjectID: project.ID, Actor: "operator", Name: "Check", Definition: def})
	require.NoError(t, err)
	since := job.UpdatedAt.Truncate(time.Hour).Add(time.Hour)
	now = since.Add(10 * time.Minute)
	ids := []string{}
	for range 5 {
		id := cronCLIUID(t)
		_, err = env.DB.ObserveCronRun(ctx, db.ObserveCronRun{ProjectID: project.ID, JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID,
			UID: id, Actor: "worker", Status: "succeeded", Summary: cron.Summary{Version: 1, Trigger: "scheduled", Message: "private output"},
			OccurrenceKey: new(since.Add(5 * time.Minute).Format(time.RFC3339))})
		require.NoError(t, err)
		ids = append(ids, id)
	}
	slices.Sort(ids)
	before, err := env.DB.MaxEventID(ctx)
	require.NoError(t, err)
	args := []string{"job", "occurrences", strings.ToLower(job.UID), "--since", since.Format(time.RFC3339), "--until", now.Format(time.RFC3339)}
	out, _, err := executeCronCLI(t, env.URL, nil, args...)
	require.NoError(t, err)
	var got cron.OccurrenceReport
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	require.Len(t, got.Slots, 2)
	require.Empty(t, got.Slots[0].Attempts)
	require.Len(t, got.Slots[1].Attempts, 5)
	plain, _, err := executeCronCLIWithoutJSON(t, env.URL, nil, args...)
	require.NoError(t, err)
	require.JSONEq(t, out, plain)
	agent, _, err := executeCronCLIWithoutJSON(t, env.URL, nil, append(args, "--agent")...)
	require.NoError(t, err)
	require.Contains(t, agent, "coverage=complete")
	rows := strings.Split(strings.TrimSpace(agent), "\n")
	require.Len(t, rows, 3)
	require.Contains(t, rows[1], "no report recorded")
	require.Contains(t, rows[1], since.Add(time.Minute).Format(time.RFC3339))
	require.NotContains(t, rows[1], "run show")
	require.NotContains(t, rows[2], "delay_s=")
	require.Contains(t, agent, "kata cron run show "+ids[0]+" --json")
	require.Contains(t, agent, "succeeded")
	require.Contains(t, agent, "omitted=2")
	require.NotContains(t, agent, ids[4])
	require.NotContains(t, agent, "private output")
	after, err := env.DB.MaxEventID(ctx)
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestCronOccurrencesRejectsInvalidBoundsAndOldDaemon(t *testing.T) {
	id := cronCLIUID(t)
	for _, args := range [][]string{
		{}, {"--since", "2026-05-01T10:00:00Z"}, {"--since", "1h", "--until", "2026-05-01T11:00:00Z"},
		{"--since", "2026-05-01T10:00:00Z", "--until", "2026-05-01T10:00:00Z"},
		{"--since", "2026-05-01T10:00:00Z", "--until", "2026-05-02T10:00:01Z"},
	} {
		out, _, err := executeCronCLI(t, "http://daemon.example", nil, append([]string{"job", "occurrences", id}, args...)...)
		var cli *cliError
		require.ErrorAs(t, err, &cli)
		require.Equal(t, kindValidation, cli.Kind)
		require.Empty(t, out)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/health" {
			t.Errorf("unexpected request to old daemon: %s", r.URL)
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"api_schema_version":"0.146.0"}`))
	}))
	t.Cleanup(server.Close)
	out, _, err := executeCronCLI(t, server.URL, nil, "job", "occurrences", id, "--since", "2026-05-01T10:00:00Z", "--until", "2026-05-01T11:00:00Z")
	var cli *cliError
	require.ErrorAs(t, err, &cli)
	require.Equal(t, "daemon_api_too_old", cli.Code)
	require.Empty(t, out)
}

// A host can expose a current API version with only a subset of operations.
// Never present an absent projection as an empty, healthy schedule.
func TestCronOccurrencesUnsupportedHost(t *testing.T) {
	id := cronCLIUID(t)
	for _, tc := range []struct {
		name, body, code string
		status           int
	}{
		{"absent", "404 page not found", "cron_occurrences_unsupported", 404},
		{"ignored", `{"jobs":[]}`, "cron_occurrences_unsupported", 200},
		{"unknown job", `{"error":{"code":"not_found","message":"cron not found"}}`, "not_found", 404},
		{"denied", `{"error":{"code":"forbidden","message":"access denied"}}`, "forbidden", 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v1/health":
					_, _ = w.Write([]byte(`{"api_schema_version":"0.147.0"}`))
				case "/api/v1/projects":
					_, _ = w.Write([]byte(`{"projects":[{"id":1,"name":"spoke-project"}]}`))
				case "/api/v1/projects/1":
					_, _ = w.Write([]byte(`{"project":{"id":1,"name":"spoke-project"},"aliases":[]}`))
				case "/api/v1/projects/1/cron/jobs/" + id + "/occurrences":
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.body))
				default:
					t.Errorf("unexpected request: %s", r.URL)
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)
			out, _, err := executeCronCLI(t, server.URL, nil, "job", "occurrences", id, "--since", "2026-05-01T10:00:00Z", "--until", "2026-05-01T11:00:00Z")
			var cli *cliError
			require.ErrorAs(t, err, &cli)
			require.Equal(t, tc.code, cli.Code)
			require.Empty(t, out)
		})
	}
}
