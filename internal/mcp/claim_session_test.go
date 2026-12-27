package mcpserver

import (
	"net/http"
	"net/http/httputil"
	"sync/atomic"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/transcript"
)

func guardedClose(ref string, session *TranscriptInput) map[string]any {
	args := map[string]any{
		"ref": ref, "mine": true, "reason": "done",
		"message":  "Completed the requested work and verified focused checks.",
		"evidence": []any{map[string]any{"type": "test", "command": "go test ./internal/example"}},
	}
	if session != nil {
		args["transcript"] = session
	}
	return args
}

func TestClaimSessionHandoff(t *testing.T) {
	session, store := newCoordinationSession(t)
	created := callAdministrationTool(t, session, "kata_create", map[string]any{"title": "Review export", "idempotency_key": "handoff"})
	issue := created["issue"].(map[string]any)
	ref := issue["ref"].(string)
	a := TranscriptInput{Agent: "worker", SessionID: "first-run"}
	b := TranscriptInput{Agent: "worker", SessionID: "second-run"}
	claim := callAdministrationTool(t, session, "kata_claim", map[string]any{"ref": ref, "ttl_seconds": 3600, "transcript": a})
	require.Equal(t, true, claim["session_bound"])
	added := callAdministrationTool(t, session, "kata_checklist", map[string]any{"ref": ref, "mine": true, "transcript": a, "action": "add", "text": "Read report"})
	callAdministrationTool(t, session, "kata_claim", map[string]any{"ref": ref, "ttl_seconds": 7200, "force": true, "transcript": b})
	show := func() any {
		return callAdministrationTool(t, session, "kata_show", map[string]any{"ref": ref})["issue"]
	}
	before := show()
	tick := map[string]any{"ref": ref, "mine": true, "transcript": a, "action": "done", "item_id": added["item_id"]}
	callToolError(t, session, "kata_claim", map[string]any{"ref": ref, "transcript": a})
	callToolError(t, session, "kata_checklist", tick)
	callToolError(t, session, "kata_close", guardedClose(ref, &a))
	callToolError(t, session, "kata_unassign", map[string]any{"ref": ref, "mine": true, "transcript": a})
	require.Equal(t, before, show())
	tick["transcript"] = b
	callAdministrationTool(t, session, "kata_checklist", tick)
	released := callAdministrationTool(t, session, "kata_unassign", map[string]any{"ref": ref, "mine": true, "transcript": b})
	require.Equal(t, true, released["changed"])
	events, err := store.EventsAfter(t.Context(), db.EventsAfterParams{
		IssueUID: issue["uid"].(string), Types: []string{"issue.assigned", "issue.assignment_renewed", "issue.unassigned"}, Limit: 20,
	})
	require.NoError(t, err)
	require.Len(t, events, 3)
	for _, event := range events {
		require.NotContains(t, event.Payload, a.SessionID)
		require.NotContains(t, event.Payload, b.SessionID)
	}
}

func TestClaimSessionAcrossFreshClients(t *testing.T) {
	f := newCronFixture(t)
	connect := func() *sdkmcp.ClientSession {
		return connectTestServerWithOptions(t, Options{
			Client: f.client, ProjectID: f.project.ID, ProjectName: f.project.Name,
			Actor: "worker", Version: "test",
		})
	}
	created := callAdministrationTool(t, connect(), "kata_create", map[string]any{"title": "Review report", "idempotency_key": "fresh"})
	ref := created["issue"].(map[string]any)["ref"].(string)
	a := TranscriptInput{Agent: "worker", SessionID: "first-run"}
	b := TranscriptInput{Agent: "worker", SessionID: "second-run"}
	claim := map[string]any{"ref": ref, "ttl_seconds": 3600, "transcript": a}
	callAdministrationTool(t, connect(), "kata_claim", claim)
	renewed := callAdministrationTool(t, connect(), "kata_claim", map[string]any{"ref": ref, "ttl_seconds": 7200})
	require.Equal(t, true, renewed["changed"])
	require.Equal(t, true, renewed["session_bound"])
	release := map[string]any{"ref": ref, "mine": true}
	callToolError(t, connect(), "kata_unassign", release)
	release["transcript"] = b
	callToolError(t, connect(), "kata_unassign", release)
	release["transcript"] = a
	callAdministrationTool(t, connect(), "kata_unassign", release)

	callAdministrationTool(t, connect(), "kata_claim", claim)
	events, err := f.store.ExpireAssignments(t.Context(), db.ExpireAssignmentsParams{
		ProjectID: f.project.ID, Now: time.Now().Add(2 * time.Hour),
	})
	require.NoError(t, err)
	require.Len(t, events, 1)
	claim["transcript"] = b
	callAdministrationTool(t, connect(), "kata_claim", claim)
	callToolError(t, connect(), "kata_unassign", release)
	release["transcript"] = b
	callAdministrationTool(t, connect(), "kata_unassign", release)
}

func TestClaimSessionDefault(t *testing.T) {
	f := newCronFixture(t)
	session := connectTestServerWithOptions(t, Options{Client: f.client, ProjectID: f.project.ID, ProjectName: f.project.Name, Actor: "worker", Version: "test", TranscriptDefault: &transcript.Transcript{Agent: "worker", SessionID: "fallback"}})
	created := callAdministrationTool(t, session, "kata_create", map[string]any{"title": "Read report", "idempotency_key": "default"})
	ref := created["issue"].(map[string]any)["ref"].(string)
	claim := callAdministrationTool(t, session, "kata_claim", map[string]any{"ref": ref, "ttl_seconds": 3600})
	require.Equal(t, true, claim["session_bound"])
	callToolError(t, session, "kata_claim", map[string]any{"ref": ref, "ttl_seconds": 3600, "transcript": TranscriptInput{Agent: "worker", SessionID: "override"}})
	callToolError(t, session, "kata_claim", map[string]any{"ref": ref, "ttl_seconds": 3600, "transcript": TranscriptInput{Agent: "worker", SessionID: "invalid id"}})
	callAdministrationTool(t, session, "kata_close", guardedClose(ref, nil))
}

func TestClaimSessionGuards(t *testing.T) {
	pair := TranscriptInput{Agent: "worker", SessionID: "first-run"}
	for _, tc := range []struct {
		name, tool, version, want string
		args                      map[string]any
	}{
		{"no session", "kata_unassign", "0.162.0", "session", map[string]any{"mine": true}},
		{"invalid override", "kata_claim", "0.162.0", "session_id", map[string]any{"transcript": TranscriptInput{Agent: "worker", SessionID: "bad id"}}},
		{"owner", "kata_unassign", "0.162.0", "expected_owner", map[string]any{"mine": true, "expected_owner": "worker", "transcript": pair}},
		{"old release", "kata_unassign", "0.159.0", "0.160.0", map[string]any{"mine": true, "transcript": pair}},
		{"unknown version", "kata_unassign", "unknown", "0.160.0", map[string]any{"mine": true, "transcript": pair}},
		{"old close", "kata_close", "0.161.0", "0.162.0", guardedClose("abc1", &pair)},
		{"old checklist", "kata_checklist", "0.161.0", "0.162.0", map[string]any{"mine": true, "transcript": pair, "action": "add", "text": "Read report"}},
		{"supported close", "kata_close", "0.162.0", "", guardedClose("abc1", &pair)},
		{"supported release", "kata_unassign", "0.160.0", "", map[string]any{"mine": true, "transcript": pair}},
		{"legacy claim", "kata_claim", "0.159.0", "", map[string]any{"ttl_seconds": 3600, "transcript": pair}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var writes, health atomic.Int32
			client := reviewClient(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/api/v1/health" {
					health.Add(1)
					writeJSON(w, map[string]any{"api_schema_version": tc.version})
					return
				}
				if r.Method != http.MethodGet {
					writes.Add(1)
					raw, err := httputil.DumpRequest(r, true)
					assert.NoError(t, err)
					assert.Empty(t, r.Header.Get(transcript.Header))
					assert.NotContains(t, string(raw), pair.SessionID)
					assert.Equal(t, (transcript.Transcript{Agent: pair.Agent, SessionID: pair.SessionID}).ClaimKey(), r.Header.Get("X-Kata-Claim-Session"))
				}
				_, _ = w.Write(daemonResponse(r))
			})
			opts := defaultCatalogOptions(client)
			opts.TranscriptConfig.Mode = config.CloseTranscriptOn
			session := connectTestServerWithOptions(t, opts)
			tc.args["ref"] = "abc1"
			result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: tc.tool, Arguments: tc.args})
			require.NoError(t, err)
			if tc.want != "" {
				require.Zero(t, writes.Load())
				require.True(t, result.IsError)
				require.Contains(t, string(mustJSON(t, result.Content)), tc.want)
				return
			}
			require.False(t, result.IsError, "%s", mustJSON(t, result.Content))
			require.Equal(t, int32(1), writes.Load())
			if tc.tool == "kata_claim" {
				require.Zero(t, health.Load())
				require.Equal(t, false, result.StructuredContent.(map[string]any)["session_bound"])
			} else {
				require.Equal(t, int32(1), health.Load())
			}
		})
	}
}
