package tui

import (
	"maps"
	"net/http"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/require"
)

func TestClientListCommentsLocalAttributionSynthetic(t *testing.T) {
	comment := map[string]any{
		"uid": "comment", "issue_uid": "issue", "project_id": 7,
		"author": "writer", "body": "moved evidence", "created_at": "2026-01-01T00:00:00Z",
		"reply": map[string]any{"uid": "target", "issue_uid": "other", "project_id": 7, "kind": "reply", "author": "reviewer", "body": "target", "created_at": "2026-01-01T00:00:00Z"},
	}
	label := map[string]any{"model": "synthetic-model", "harness": "pi", "matched_by": "window"}
	for _, tc := range []struct {
		name           string
		snapshotStatus int
		want           bool
	}{{"authorized", 200, true}, {"unavailable", 503, false}} {
		t.Run(tc.name, func(t *testing.T) {
			client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/ui/snapshot" {
					if tc.snapshotStatus != 200 {
						w.WriteHeader(tc.snapshotStatus)
						return
					}
					local := make(map[string]any, len(comment)+2)
					maps.Copy(local, comment)
					local["local_attribution"] = label
					local["reply_local_attribution"] = label
					respondJSON(t, w, map[string]any{"selected": map[string]any{"issue": map[string]any{"uid": "issue"}, "comments": []any{local}}})
					return
				}
				respondJSON(t, w, map[string]any{"issue": map[string]any{"uid": "issue", "short_id": "abc4", "status": "open"}, "comments": []any{comment}, "links": []any{}, "labels": []any{}})
			})
			got, err := client.ListComments(t.Context(), 7, "abc4")
			require.NoError(t, err)
			require.Len(t, got, 1)
			if tc.want {
				require.NotNil(t, got[0].LocalAttribution)
				require.NotNil(t, got[0].ReplyLocalAttribution)
			} else {
				require.Nil(t, got[0].LocalAttribution)
				require.Nil(t, got[0].ReplyLocalAttribution)
			}
			chunks := commentChunks(got, 120, 0, tabState{})
			plain := ansi.Strip(strings.Join(chunks[0].lines, "\n"))
			if tc.want {
				require.Contains(t, plain, "writer / synthetic-model (pi)")
				require.Contains(t, plain, "reviewer [pi/synthetic-model]")
			} else {
				require.NotContains(t, plain, "synthetic-model")
			}
		})
	}
}
