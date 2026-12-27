package mcpserver

import (
	"encoding/json"
	"net/http"
	"net/http/httputil"
	"sync/atomic"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/transcript"
)

func TestClaimSessionGuards(t *testing.T) {
	pair := TranscriptInput{Agent: "worker", SessionID: "first-run"}
	explicit := transcript.Transcript{Agent: pair.Agent, SessionID: pair.SessionID}
	fallback := &transcript.Transcript{Agent: "worker", SessionID: "fallback"}
	closeArgs := func() map[string]any {
		return map[string]any{
			"mine": true, "transcript": pair, "reason": "done",
			"message":  "Completed the requested work and verified focused checks.",
			"evidence": []any{map[string]any{"type": "test", "command": "go test ./internal/example"}},
		}
	}
	for _, tc := range []struct {
		name, tool, version, want string
		args                      map[string]any
		defaultSession            *transcript.Transcript
		wantKey                   string
		bound                     bool
		health                    int32
	}{
		{name: "strict missing session", tool: "kata_claim", want: "require_session requires a session",
			args: map[string]any{"require_session": true, "ttl_seconds": 3600}},
		{name: "strict permanent", tool: "kata_claim", want: "require_session requires ttl_seconds",
			args: map[string]any{"require_session": true, "transcript": pair}},
		{name: "strict force", tool: "kata_claim", want: "require_session and force",
			args: map[string]any{"require_session": true, "transcript": pair, "ttl_seconds": 3600, "force": true}},
		{name: "strict short", tool: "kata_claim", want: "minimum",
			args: map[string]any{"require_session": true, "transcript": pair, "ttl_seconds": 59}},
		{name: "strict old", tool: "kata_claim", version: "0.159.0", want: "require_session requires daemon API 0.160.0", health: 1,
			args: map[string]any{"require_session": true, "transcript": pair, "ttl_seconds": 3600, "if_unowned": true}},
		{name: "strict unknown", tool: "kata_claim", want: "0.160.0", health: 1,
			args: map[string]any{"require_session": true, "transcript": pair, "ttl_seconds": 3600}},
		{name: "strict acquire", tool: "kata_claim", version: "0.160.0", health: 1, defaultSession: fallback, wantKey: explicit.ClaimKey(), bound: true,
			args: map[string]any{"require_session": true, "transcript": pair, "ttl_seconds": 3600, "if_unowned": true}},
		{name: "strict renew", tool: "kata_claim", version: "0.160.0", health: 1, defaultSession: fallback, wantKey: fallback.ClaimKey(), bound: true,
			args: map[string]any{"require_session": true, "ttl_seconds": 3600}},
		{name: "no session", tool: "kata_unassign", version: "0.160.0", want: "session", args: map[string]any{"mine": true}},
		{name: "invalid override", tool: "kata_claim", version: "0.160.0", want: "session_id", defaultSession: fallback,
			args: map[string]any{"transcript": TranscriptInput{Agent: "worker", SessionID: "bad id"}}},
		{name: "owner", tool: "kata_unassign", version: "0.160.0", want: "expected_owner",
			args: map[string]any{"mine": true, "expected_owner": "worker", "transcript": pair}},
		{name: "old release", tool: "kata_unassign", version: "0.159.0", want: "0.160.0", args: map[string]any{"mine": true, "transcript": pair}},
		{name: "old close", tool: "kata_close", version: "0.159.0", want: "0.160.0", args: closeArgs()},
		{name: "old checklist", tool: "kata_checklist", version: "0.159.0", want: "0.160.0",
			args: map[string]any{"mine": true, "transcript": pair, "action": "add", "text": "Read report"}},
		{name: "supported close", tool: "kata_close", version: "0.160.0", wantKey: explicit.ClaimKey(), args: closeArgs()},
		{name: "supported release", tool: "kata_unassign", version: "0.160.0", wantKey: explicit.ClaimKey(), args: map[string]any{"mine": true, "transcript": pair}},
		{name: "supported checklist", tool: "kata_checklist", version: "0.160.0", wantKey: explicit.ClaimKey(), defaultSession: fallback,
			args: map[string]any{"mine": true, "transcript": pair, "action": "add", "text": "Read report"}},
		{name: "legacy claim", tool: "kata_claim", version: "0.159.0", defaultSession: fallback, wantKey: explicit.ClaimKey(),
			args: map[string]any{"ttl_seconds": 3600, "transcript": pair}},
		{name: "default claim", tool: "kata_claim", version: "0.160.0", defaultSession: fallback, wantKey: fallback.ClaimKey(), bound: true,
			args: map[string]any{"ttl_seconds": 3600, "force": true}},
		{name: "renew without session", tool: "kata_claim", version: "0.160.0", bound: true, args: map[string]any{"ttl_seconds": 7200}},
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
					assert.Equal(t, tc.wantKey, r.Header.Get("X-Kata-Claim-Session"))
					if tc.tool == "kata_checklist" {
						assert.Equal(t, pair.SessionID, transcript.Decode(r.Header.Get(transcript.Header)).SessionID)
					} else {
						raw, err := httputil.DumpRequest(r, true)
						assert.NoError(t, err)
						assert.Empty(t, r.Header.Get(transcript.Header))
						assert.NotContains(t, string(raw), pair.SessionID)
						assert.NotContains(t, string(raw), fallback.SessionID)
					}
					var body map[string]any
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
					switch tc.tool {
					case "kata_close", "kata_checklist":
						assert.Equal(t, true, body["require_claim"])
					case "kata_unassign":
						assert.Equal(t, true, body["release"])
					case "kata_claim":
						assert.Equal(t, tc.args["require_session"], body["require_session"])
						assert.Equal(t, tc.args["if_unowned"], body["if_unowned"])
						assert.EqualValues(t, tc.args["ttl_seconds"], body["ttl_seconds"])
						if tc.args["force"] == true {
							assert.Equal(t, true, body["force"])
						}
						if tc.bound {
							var reply map[string]any
							assert.NoError(t, json.Unmarshal(daemonResponse(r), &reply))
							reply["session_bound"] = true
							writeJSON(w, reply)
							return
						}
					}
				}
				_, _ = w.Write(daemonResponse(r))
			})
			opts := defaultCatalogOptions(client)
			opts.TranscriptDefault = tc.defaultSession
			opts.TranscriptConfig.Mode = config.CloseTranscriptOn
			session := connectTestServerWithOptions(t, opts)
			tc.args["ref"] = "abc1"
			result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: tc.tool, Arguments: tc.args})
			require.NoError(t, err)
			if tc.tool == "kata_claim" {
				require.Equal(t, tc.health, health.Load())
			}
			if tc.want != "" {
				require.Zero(t, writes.Load())
				require.True(t, result.IsError)
				require.Contains(t, string(mustJSON(t, result.Content)), tc.want)
				return
			}
			require.False(t, result.IsError, "%s", mustJSON(t, result.Content))
			require.Equal(t, int32(1), writes.Load())
			if tc.tool == "kata_claim" {
				require.Equal(t, tc.bound, result.StructuredContent.(map[string]any)["session_bound"])
			} else {
				require.Equal(t, int32(1), health.Load())
			}
		})
	}
}
