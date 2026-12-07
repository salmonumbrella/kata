package mcpserver

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMCPCommentFindingFields(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version string
		wantErr string
	}{
		{name: "current daemon", version: "0.103.0"},
		{name: "older daemon", version: "0.102.0", wantErr: "review findings requires daemon API 0.103.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sent map[string]any
			client := reviewClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/health":
					writeJSON(w, map[string]any{"api_schema_version": tc.version})
				case "/api/v1/projects":
					writeJSON(w, map[string]any{"projects": []any{projectJSON(1, "01HAAAAAAAAAAAAAAAAAAAAAAA", "example-project")}})
				case "/api/v1/projects/1/issues/aaaa/comments":
					require.NoError(t, json.NewDecoder(r.Body).Decode(&sent))
					writeJSON(w, map[string]any{"issue": map[string]any{"uid": "issue"}, "comment": map[string]any{"uid": "comment", "body": "Finding", "finding_severity": "blocker", "finding_scope": "a.go:L3", "finding_key": "r1-1"}, "changed": false})
				default:
					http.NotFound(w, r)
				}
			})
			scope, err := NewAllowlistScope([]ProjectIdentity{{ID: 1, UID: "01HAAAAAAAAAAAAAAAAAAAAAAA", Name: "example-project"}})
			require.NoError(t, err)
			h := toolHandlers{options: Options{Client: client, Scope: scope, Actor: "worker"}}
			_, out, err := h.comment(t.Context(), nil, CommentInput{Ref: "example-project#aaaa", Body: "Finding", IdempotencyKey: "finding-key", FindingSeverity: "blocker", FindingScope: "a.go:L3", FindingKey: "r1-1"})
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				require.Nil(t, sent, "an older daemon must not receive the request")
				return
			}
			require.NoError(t, err)
			require.Equal(t, "blocker", sent["finding_severity"])
			require.Equal(t, "a.go:L3", sent["finding_scope"])
			require.Equal(t, "r1-1", sent["finding_key"])
			require.NotContains(t, sent, "finding_disposition")
			require.Equal(t, "blocker", out.Comment.FindingSeverity)
			require.Equal(t, "r1-1", out.Comment.FindingKey)
			require.False(t, out.Changed)
		})
	}
}
