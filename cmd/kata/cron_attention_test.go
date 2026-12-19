package main

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestCronAttention(t *testing.T) {
	ctx := t.Context()
	var now time.Time
	env := testenv.New(t, func(c *daemon.ServerConfig) { c.UIClock = func() time.Time { return now } })
	p, err := env.DB.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	def := cronCLIJob(t).Definition.Native()
	def.Enabled, def.GraceSeconds = true, 60
	def.Trigger = cron.Trigger{Kind: "cron", Cron: "*/5 * * * *", Timezone: "UTC"}
	job, _, err := env.DB.PutCronJob(ctx, db.PutCronJob{ProjectID: p.ID, Actor: "worker", Name: "Check", Definition: def})
	require.NoError(t, err)
	first := job.UpdatedAt.Truncate(time.Hour).Add(time.Hour)
	now = first.Add(10 * time.Minute)
	_, err = env.DB.ObserveCronRun(ctx, db.ObserveCronRun{ProjectID: p.ID, UID: cronCLIUID(t), JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID,
		Actor: "worker", Status: "succeeded", OccurrenceKey: new(first.Add(5 * time.Minute).Format(time.RFC3339)), Summary: cron.Summary{Version: 1, Trigger: "scheduled", Message: "private output"}})
	require.NoError(t, err)
	target, err := url.Parse(env.URL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var requests atomic.Int32
	path := fmt.Sprintf("/api/v1/projects/%d/cron/jobs", p.ID)
	start, end := first.Format(time.RFC3339), now.Format(time.RFC3339)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/cron/") {
			requests.Add(1)
			q := r.URL.Query()
			if r.Method != http.MethodGet || r.URL.Path != path || q.Get("include") != "attention" || q.Get("since") != start || q.Get("until") != end || len(q) != 3 {
				t.Errorf("unexpected cron request: %s %s", r.Method, r.URL)
			}
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	before, err := env.DB.MaxEventID(ctx)
	require.NoError(t, err)
	args := []string{"job", "list", "--attention", "--since", start, "--until", end}
	out, _, err := executeCronCLI(t, server.URL, nil, args...)
	require.NoError(t, err)
	require.Equal(t, int32(1), requests.Load())
	require.NotContains(t, out, "private output")
	var got struct {
		Jobs []struct {
			Command string `json:"occurrences_command"`
			Count   int    `json:"unreported_count"`
		} `json:"jobs"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	require.Len(t, got.Jobs, 1)
	require.Equal(t, 1, got.Jobs[0].Count)
	command := got.Jobs[0].Command
	require.Contains(t, command, "kata cron job occurrences "+job.UID)
	agent, _, err := executeCronCLIWithoutJSON(t, server.URL, nil, append(args, "--agent")...)
	require.NoError(t, err)
	require.Equal(t, int32(2), requests.Load())
	require.Contains(t, agent, command)
	require.Contains(t, agent, "incomplete_jobs=0")
	require.Contains(t, agent, "unsupported_jobs=0")
	require.Contains(t, agent, "unreported=1")
	// The printed command works from an unbound directory on the same daemon.
	detail, err := executeCronFleetCLI(t, env.URL, strings.Fields(command)[2:]...)
	require.NoError(t, err)
	var single cron.OccurrenceReport
	require.NoError(t, json.Unmarshal([]byte(detail), &single))
	require.Equal(t, "unreported", single.Slots[0].State)
	require.Equal(t, "reported", single.Slots[1].State)
	for _, status := range []string{"succeeded", "failed,unknown,never_ran"} {
		listing, _, err := executeCronCLI(t, env.URL, nil, "job", "list", "--status", status)
		require.NoError(t, err)
		require.NotContains(t, listing, `"attention"`)
		require.Equal(t, status == "succeeded", strings.Contains(listing, job.UID))
	}
	after, err := env.DB.MaxEventID(ctx)
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestCronAttentionInvalidFlagsAndOlderDaemon(t *testing.T) {
	bounds := []string{"--since", "2026-05-01T10:00:00Z", "--until", "2026-05-01T11:00:00Z"}
	args := slices.Clip(append([]string{"job", "list", "--attention"}, bounds...))
	for _, bad := range [][]string{
		{"job", "list", "--attention"}, {"job", "list", "--since", bounds[1], "--until", bounds[3]},
		append(args, "--all"), append(args, "--include-deleted"), append(args, "--status", "failed"),
		{"job", "list", "--attention", "--since", "yesterday", "--until", bounds[3]},
	} {
		out, err := executeCronFleetCLI(t, "http://daemon.example", bad...)
		var cli *cliError
		require.ErrorAs(t, err, &cli)
		require.Equal(t, kindValidation, cli.Kind)
		require.Empty(t, out)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/health" {
			t.Errorf("unexpected request: %s", r.URL)
		}
		_, _ = w.Write([]byte(`{"api_schema_version":"0.147.0"}`))
	}))
	t.Cleanup(server.Close)
	_, _, err := executeCronCLI(t, server.URL, nil, args...)
	var cli *cliError
	require.ErrorAs(t, err, &cli)
	require.Equal(t, "daemon_api_too_old", cli.Code)
}

func TestCronAttentionUnsupportedHost(t *testing.T) {
	for _, tc := range []struct {
		name, body, code string
		status           int
	}{
		{"ignored", `{"jobs":[{"name":"Private configuration"}],"last_runs":{},"passovers":{},"project_pause":null}`, "cron_attention_unsupported", 200},
		{"not implemented", "unsupported", "cron_attention_unsupported", 501},
		{"absent", "404 page not found", "cron_attention_unsupported", 404},
		{"denied", `{"error":{"code":"forbidden","message":"access denied"}}`, "forbidden", 403},
		{"project limit", `{"error":{"code":"validation","message":"use kata cron job occurrences"}}`, "validation", 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v1/health":
					_, _ = w.Write([]byte(`{"api_schema_version":"0.148.0"}`))
				case "/api/v1/projects":
					_, _ = w.Write([]byte(`{"projects":[{"id":1,"name":"spoke-project"}]}`))
				case "/api/v1/projects/1":
					_, _ = w.Write([]byte(`{"project":{"id":1,"name":"spoke-project"},"aliases":[]}`))
				case "/api/v1/projects/1/cron/jobs":
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.body))
				default:
					t.Errorf("unexpected request: %s", r.URL)
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)
			out, _, err := executeCronCLI(t, server.URL, nil, "job", "list", "--attention", "--since", "2026-05-01T10:00:00Z", "--until", "2026-05-01T11:00:00Z")
			var cli *cliError
			require.ErrorAs(t, err, &cli)
			require.Equal(t, tc.code, cli.Code)
			require.Empty(t, out)
		})
	}
}
