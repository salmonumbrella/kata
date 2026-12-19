package daemon

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
)

func TestUISnapshotAttributionAndMovedTargetScopeFence(t *testing.T) {
	for _, kind := range []string{"comment attribution", "reply attribution", "moved target"} {
		t.Run(kind, func(t *testing.T) {
			store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "test.db"))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, store.Close()) })
			project, err := store.CreateProject(t.Context(), "example-project")
			require.NoError(t, err)
			root := createScopedAuthIssue(t, store, project.ID, "Root", nil)
			child := createScopedAuthIssue(t, store, project.ID, "Scoped child", &root)
			parent, err := store.ParentOf(t.Context(), child.ID)
			require.NoError(t, err)
			ctx := withScopedAuthorizationTestPrincipal(t, store, project, root)
			handler := withScopedPrincipalRevalidation(store, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.NoError(t, authorizeIssueScopedIssue(r.Context(), store, root))
				comment := db.Comment{UID: "01AAAAAAAAAAAAAAAAAAAAAAAA", IssueID: root.ID, Body: "Response"}
				attribution := &db.CommentLocalAttribution{CreationIssueID: child.ID, Model: "synthetic-model", Harness: "synthetic-harness", MatchedBy: "synthetic"}
				graph := db.CommentGraphData{}
				if kind == "comment attribution" {
					comment.LocalAttribution = attribution
				} else {
					target := db.CommentGraphRecord{Comment: db.Comment{UID: "01BBBBBBBBBBBBBBBBBBBBBBBB", IssueID: root.ID, Body: "Target"}, IssueUID: root.UID, IssueShortID: root.ShortID, ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name}
					comment.ReplyToUID, comment.ReplyKind = target.Comment.UID, "reply"
					if kind == "reply attribution" {
						target.Comment.LocalAttribution = attribution
					} else {
						target.Comment.IssueID, target.IssueUID, target.IssueShortID = child.ID, child.UID, child.ShortID
					}
					graph.Targets = map[string]db.CommentGraphTarget{target.Comment.UID: {Status: "moved", Record: &target}}
				}
				graph.Comments = []db.CommentGraphRecord{{Comment: comment, IssueUID: root.UID, IssueShortID: root.ShortID, ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name}}
				out, err := snapshotResponse(r.Context(), db.UISnapshotData{SelectedIssue: &db.UIIssue{Issue: root}, CommentGraph: graph}, normalizedUISnapshotIntent{SelectedIssueUID: root.UID}, uiPolicy{}, "validator")
				require.NoError(t, err)
				body, err := json.Marshal(out.Body)
				require.NoError(t, err)
				if kind == "moved target" {
					require.Contains(t, string(body), "01BBBBBBBBBBBBBBBBBBBBBBBB")
					require.Contains(t, string(body), "moved")
				} else {
					require.Contains(t, string(body), "synthetic-model")
				}
				require.NoError(t, store.DeleteLinkByID(t.Context(), parent.ID))
				_, err = w.Write(body)
				require.NoError(t, err)
			}))
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequestWithContext(ctx, http.MethodGet, "/", nil))
			require.Equal(t, http.StatusNotFound, response.Code, response.Body.String())
			require.NotContains(t, response.Body.String(), "synthetic-model")
			require.NotContains(t, response.Body.String(), "01BBBBBBBBBBBBBBBBBBBBBBBB")
		})
	}
}
