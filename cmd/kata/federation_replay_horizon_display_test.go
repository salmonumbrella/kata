package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

// setupFederationReplayHorizonCLIState binds one direct spoke and one hub with
// synthetic stored replay horizons.
func setupFederationReplayHorizonCLIState(t *testing.T) *testenv.Env {
	t.Helper()
	resetFlags(t)
	env := testenv.New(t)
	ctx := t.Context()
	spoke, err := env.DB.CreateProject(ctx, "spoke-horizon")
	require.NoError(t, err)
	_, err = env.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: spoke.ID, Role: db.FederationRoleSpoke, HubURL: "http://127.0.0.1:7373",
		HubProjectID: 42, HubProjectUID: "01HZNQ7VFPK1XGD8R5MABCD4H1",
		ReplayHorizonEventID: 9001, PullCursorEventID: 9005, Actor: "tester", Enabled: true,
	})
	require.NoError(t, err)
	hub, err := env.DB.CreateProject(ctx, "hub-horizon")
	require.NoError(t, err)
	_, err = env.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: hub.ID, Role: db.FederationRoleHub, HubProjectUID: hub.UID,
		ReplayHorizonEventID: 501, Enabled: true,
	})
	require.NoError(t, err)
	return env
}

func federationStatusBlock(t *testing.T, out, project string) string {
	t.Helper()
	for block := range strings.SplitSeq(out, "\n\n") {
		if strings.HasPrefix(block, project+"\n") {
			return block
		}
	}
	require.Failf(t, "missing status block", "project %q in %q", project, out)
	return ""
}

func federationStatusAgentRow(t *testing.T, out, project string) string {
	t.Helper()
	for line := range strings.SplitSeq(out, "\n") {
		if strings.Contains(line, "project="+project+" ") {
			return line
		}
	}
	require.Failf(t, "missing agent row", "project %q in %q", project, out)
	return ""
}

func TestFederationStatusTextShowsReplayHorizon(t *testing.T) {
	env := setupFederationReplayHorizonCLIState(t)
	out := requireCmdOutput(t, env, "federation", "status")

	spoke := federationStatusBlock(t, out, "spoke-horizon")
	assert.Contains(t, spoke,
		"  push cursor: 0\n  replay horizon: hub event 9001; history before it may be missing on this spoke\n")
	hub := federationStatusBlock(t, out, "hub-horizon")
	assert.Contains(t, hub, "  push cursor: 0\n  replay horizon: local event 501\n")
	assert.NotContains(t, hub, "may be missing")
}

func TestFederationStatusAgentShowsReplayHorizon(t *testing.T) {
	env := setupFederationReplayHorizonCLIState(t)
	out := requireCmdOutput(t, env, "--agent", "federation", "status")

	assert.Contains(t, federationStatusAgentRow(t, out, "spoke-horizon"), " push_cursor=0 replay_horizon=9001 ")
	assert.Contains(t, federationStatusAgentRow(t, out, "hub-horizon"), " push_cursor=0 replay_horizon=501 ")
}

func TestFederationStatusJSONKeepsReplayHorizon(t *testing.T) {
	env := setupFederationReplayHorizonCLIState(t)
	for _, args := range [][]string{
		{"--json", "federation", "status"},
		{"federation", "status", "--project", "spoke-horizon", "--format", "json"},
	} {
		var body struct {
			Statuses []map[string]any `json:"statuses"`
		}
		require.NoError(t, json.Unmarshal([]byte(requireCmdOutput(t, env, args...)), &body))
		found := false
		for _, status := range body.Statuses {
			if status["project_name"] == "spoke-horizon" {
				found = true
				assert.EqualValues(t, 9001, status["replay_horizon_event_id"], "args %v", args)
			}
		}
		assert.True(t, found, "args %v", args)
	}
}

// An older daemon sends no replay horizon; status prints no line and no value.
func TestFederationStatusWithoutReplayHorizonPrintsNothing(t *testing.T) {
	resetFlags(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/health":
			_, _ = w.Write([]byte(`{"ok":true,"api_schema_version":"0.78.0"}`))
		case "/api/v1/federation/status":
			_, _ = w.Write([]byte(`{"statuses":[{"project_id":1,"project_uid":"01HZNQ7VFPK1XGD8R5MABCD4H3","project_name":"spoke-older","role":"spoke","enabled":true,"push_enabled":false,"pull_cursor_event_id":5,"push_cursor_event_id":0,"pending_push_count":0,"pending_push_high_water_event_id":0,"enrollment_count":0,"live_claim_count":0,"pending_claim_count":0,"active_quarantine_count":0,"active_quarantines":[],"unresolved_violation_count":0,"recent_violation_count":0,"recent_violations":[]}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	ctx := contextWithBaseURL(t.Context(), server.URL)

	human, _, err := executeRootCapture(t, ctx, "federation", "status")
	require.NoError(t, err)
	assert.Contains(t, human, "spoke-older\n")
	assert.NotContains(t, human, "replay horizon")

	resetFlags(t)
	agent, _, err := executeRootCapture(t, ctx, "--agent", "federation", "status")
	require.NoError(t, err)
	assert.Contains(t, agent, "project=spoke-older")
	assert.NotContains(t, agent, "replay_horizon")
}
