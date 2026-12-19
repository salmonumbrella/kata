package daemon_test

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
)

func TestLocalOwnerCommentAttribution(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		f := newProjectAccessFixture(t, store)
		_, event, err := store.CreateComment(t.Context(), db.CreateCommentParams{IssueID: f.issue.ID, Author: "member", Body: "Synthetic comment"})
		require.NoError(t, err)
		exec := store.(interface {
			ExecContext(context.Context, string, ...any) (sql.Result, error)
		})
		_, err = exec.ExecContext(t.Context(), `UPDATE events SET model_lookup='{"state":"verified"}', model='synthetic-model', harness='synthetic-harness', matched_by='invocation' WHERE uid=$1`, event.UID)
		require.NoError(t, err)

		comments, err := store.CommentsByIssue(t.Context(), f.issue.ID)
		require.NoError(t, err)
		require.Len(t, comments, 1)
		require.Nil(t, comments[0].LocalAttribution)

		server := daemon.NewServer(daemon.ServerConfig{DB: store, Broadcaster: daemon.NewEventBroadcaster()})
		t.Cleanup(func() { require.NoError(t, server.Close()) })
		local := httptest.NewServer(server.Handler())
		t.Cleanup(local.Close)
		f.server = local
		path := "/api/v1/ui/snapshot?view=all-open&project_uid=" + f.private.UID + "&selected_issue_uid=" + f.issue.UID
		status, _, body := f.request(t, http.MethodGet, path, "", nil, nil)
		require.Equal(t, http.StatusOK, status, string(body))
		require.Contains(t, string(body), "synthetic-model")
		status, _, body = f.request(t, http.MethodGet, path, "", nil, map[string]string{requestProjectScopeHeader: requestScopeValue(t, f.public.UID)})
		require.Equal(t, http.StatusNotFound, status, string(body))
		require.NotContains(t, string(body), "synthetic-model")
	})
}
