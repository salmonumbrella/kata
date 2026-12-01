package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
)

func TestFederationStatusReplayHorizonPresentation(t *testing.T) {
	body := api.FederationStatusBody{Statuses: []api.FederationProjectStatus{
		{ProjectName: "spoke-a", Role: "spoke", ReplayHorizonEventID: 9},
		{ProjectName: "hub-a", Role: "hub", ReplayHorizonEventID: 501},
		{ProjectName: "zero", Role: "spoke"},
	}}
	var human, agent bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&human)
	require.NoError(t, printFederationStatus(cmd, body))
	assert.Contains(t, human.String(), "  push cursor: 0\n  replay horizon: hub event 9; history before it may be missing on this spoke\n")
	assert.Contains(t, human.String(), "  push cursor: 0\n  replay horizon: local event 501\n")
	assert.Equal(t, 2, strings.Count(human.String(), "replay horizon"))
	cmd.SetOut(&agent)
	require.NoError(t, printFederationStatusAgent(cmd, body))
	assert.Contains(t, agent.String(), " push_cursor=0 replay_horizon=9 ")
	assert.Contains(t, agent.String(), " push_cursor=0 replay_horizon=501 ")
	assert.Equal(t, 2, strings.Count(agent.String(), "replay_horizon"))
}

// An older daemon sends no replay horizon; global status still runs against it
// and prints no line and no value.
func TestFederationStatusWithoutReplayHorizonPrintsNothing(t *testing.T) {
	resetFlags(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/health":
			_, _ = w.Write([]byte(`{"ok":true,"api_schema_version":"0.78.0"}`))
		case "/api/v1/federation/status":
			_, _ = w.Write([]byte(`{"statuses":[{"project_id":1,"project_name":"spoke-older","role":"spoke","enabled":true,"pull_cursor_event_id":5}]}`))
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
