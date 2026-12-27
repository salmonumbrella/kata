package storetest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
)

func TestCommentMutationResponsesRespectNativeProjectPermissions(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		f := daemontest.NewProjectAccessFixture(t, store)
		targetIssue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{
			ProjectID: f.Public.ID, Title: "Reply target", Author: "member",
		})
		require.NoError(t, err)
		target, _, err := store.CreateComment(t.Context(), db.CreateCommentParams{
			IssueID: targetIssue.ID, Author: "member", Body: "Finding",
		})
		require.NoError(t, err)

		path := daemontest.IssueURLRef(f.Public.ID, f.Visible.UID, "comments")
		writeBody := map[string]string{"body": "Response", "reply_to": target.UID, "kind": "reply"}
		replies := make(map[string]db.Comment)
		for _, actor := range []string{"member", "nonmember"} {
			status, _, raw := f.Request(t, http.MethodPost, path, actor, writeBody,
				map[string]string{"Idempotency-Key": "reply-" + actor})
			require.Equal(t, http.StatusOK, status, string(raw))
			var created struct {
				Comment db.Comment `json:"comment"`
			}
			require.NoError(t, json.Unmarshal(raw, &created))
			require.Equal(t, target.UID, created.Comment.ReplyToUID)
			require.Equal(t, "reply", created.Comment.ReplyKind)
			replies[actor] = created.Comment
		}
		_, err = store.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{
			IssueID: targetIssue.ID, FromProjectID: f.Public.ID, ToProjectID: f.Private.ID,
			IfMatchRev: targetIssue.Revision, Actor: "member",
		})
		require.NoError(t, err)

		for _, actor := range []string{"member", "nonmember"} {
			t.Run(actor, func(t *testing.T) {
				status, _, raw := f.Request(t, http.MethodGet,
					daemontest.IssueURLRef(f.Private.ID, targetIssue.UID, ""), actor, nil, nil)
				if actor == "member" {
					require.Equal(t, http.StatusOK, status, string(raw))
				} else {
					require.Equal(t, http.StatusNotFound, status, string(raw))
				}
				for _, operation := range []string{"edit", "idempotent replay"} {
					t.Run(operation, func(t *testing.T) {
						var status int
						var raw []byte
						if operation == "edit" {
							status, _, raw = f.Request(t, http.MethodPatch, path+"/"+replies[actor].UID,
								actor, map[string]string{"actor": actor, "body": "Edited response"}, nil)
						} else {
							status, _, raw = f.Request(t, http.MethodPost, path, actor, writeBody,
								map[string]string{"Idempotency-Key": "reply-" + actor})
						}
						require.Equal(t, http.StatusOK, status, string(raw))
						var result struct {
							Comment db.Comment `json:"comment"`
						}
						require.NoError(t, json.Unmarshal(raw, &result))
						require.Equal(t, replies[actor].UID, result.Comment.UID)
						require.Equal(t, "Edited response", result.Comment.Body)
						if actor == "member" {
							assert.Equal(t, target.UID, result.Comment.ReplyToUID)
							assert.Equal(t, "reply", result.Comment.ReplyKind)
						} else {
							assert.NotContains(t, string(raw), target.UID)
							assert.NotContains(t, string(raw), `"reply_to_uid"`)
							assert.NotContains(t, string(raw), `"reply_kind"`)
						}
					})
				}
			})
		}
	})
}

func TestChecklistCommentRechecksStepInTransaction(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		const id = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
		f := daemontest.NewProjectAccessFixture(t, store)
		path := fmt.Sprintf("/api/v1/projects/%d/issues/%s/", f.Public.ID, f.Visible.ShortID)
		set := func(text string) {
			t.Helper()
			item := map[string]any{"id": id, "text": text, "done": false}
			status, _, body := f.Request(t, http.MethodPost, path+"metadata", "member", map[string]any{
				"actor": "member", "patch": map[string]any{"checklist": []any{item}},
			}, nil)
			require.Equal(t, 200, status, string(body))
		}
		request := map[string]string{"actor": "member", "body": "Result", "reply_to": "checklist:" + id, "kind": "reply"}
		race := func(before func(), code string, wantComments int) {
			t.Helper()
			set("Retry")
			wrapped := projectAccessBeforeComment{Storage: store, before: before}
			racing := projectAccessFixtureWithStorage(t, f, wrapped)
			status, _, body := racing.Request(t, http.MethodPost, path+"comments", "member", request, nil)
			daemontest.AssertAPIError(t, status, body, 409, code)
			comments, err := store.CommentsByIssue(t.Context(), f.Visible.ID)
			require.NoError(t, err)
			assert.Len(t, comments, wantComments)
		}
		race(func() { set("Renamed") }, "metadata_guard_failed", 0)
		race(func() {
			_, _, _, err := store.CloseIssue(t.Context(), f.Visible.ID, "done", "member", "Closed issue", nil)
			require.NoError(t, err)
		}, "issue_closed", 0)
		_, _, _, err := store.ReopenIssue(t.Context(), f.Visible.ID, "member")
		require.NoError(t, err)
		race(func() {
			status, _, body := f.Request(t, http.MethodPost, path+"comments", "member", request, nil)
			require.Equal(t, 200, status, string(body))
		}, "metadata_guard_failed", 1)
	})
}
