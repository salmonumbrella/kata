package daemon_test

import (
	"context"
	"database/sql"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

// Preserve the native read check when interposing at response release.
type snapshotPolicyReleaseStore struct {
	projectAccessUIReleaseStore
}

func (s snapshotPolicyReleaseStore) ProjectAccessReadTransactionCheck(ctx context.Context, tx db.Transaction, actor, uid string) error {
	return s.Storage.(interface {
		ProjectAccessReadTransactionCheck(context.Context, db.Transaction, string, string) error
	}).ProjectAccessReadTransactionCheck(ctx, tx, actor, uid)
}

func TestProjectAccessSnapshotPolicyRevocationAtRelease(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		f := newProjectAccessFixture(t, store)
		_, event, err := store.CreateComment(t.Context(), db.CreateCommentParams{IssueID: f.issue.ID, Author: "member", Body: "Synthetic comment"})
		require.NoError(t, err)
		exec := store.(interface {
			ExecContext(context.Context, string, ...any) (sql.Result, error)
		})
		_, err = exec.ExecContext(t.Context(), `UPDATE events SET model_lookup='{"state":"verified"}', model='synthetic-model', harness='synthetic-harness', matched_by='invocation' WHERE uid=$1`, event.UID)
		require.NoError(t, err)
		ui := store.(db.UIStore)
		armed, revoked := false, false
		wrapped := snapshotPolicyReleaseStore{projectAccessUIReleaseStore{Storage: store, ui: ui, afterSnapshot: func() {
			if !armed || revoked {
				return
			}
			revoked = true
			_, err := store.SetTeamMembership(t.Context(), f.team.UID, "member", false, "admin")
			require.NoError(t, err)
		}}}
		f = projectAccessFixtureWithStorage(t, f, wrapped)
		path := "/api/v1/ui/snapshot?view=all-open&project_uid=" + f.private.UID + "&selected_issue_uid=" + f.issue.UID
		status, _, body := f.request(t, http.MethodGet, path, "member", nil, nil)
		require.Equal(t, http.StatusOK, status, string(body))
		require.Contains(t, string(body), "synthetic-model")
		armed = true
		status, _, body = f.request(t, http.MethodGet, path+"&include_history=true", "member", nil, nil)
		require.True(t, revoked)
		require.Equal(t, http.StatusNotFound, status, string(body))
		require.NotContains(t, string(body), "synthetic-model")
	})
}
