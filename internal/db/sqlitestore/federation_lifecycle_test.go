package sqlitestore

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestLifecycleResetAtomicAcrossReopen(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "kata.db")
	open := func() *Store {
		store, err := Open(ctx, path)
		require.NoError(t, err)
		return store
	}
	store := open()
	t.Cleanup(func() { _ = store.Close() })
	project, err := store.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	binding := db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: 1, HubProjectUID: project.UID, Actor: "new-actor", Enabled: true, PushEnabled: true}
	_, err = store.UpsertFederationBinding(ctx, binding)
	require.NoError(t, err)
	_, err = store.LeaveFederationReplica(ctx, project.ID)
	require.NoError(t, err)
	kept, event, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "retained", Author: "old-actor"})
	require.NoError(t, err)
	_, comment, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: kept.ID, Author: "old-actor", Body: "kept during preparation"})
	require.NoError(t, err)
	removed, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "removed", Author: "new-actor"})
	require.NoError(t, err)
	_, edge, err := store.CreateLinkAndEvent(ctx,
		db.CreateLinkParams{FromIssueID: removed.ID, ToIssueID: kept.ID, Type: "blocks", Author: "new-actor"},
		db.LinkEventParams{EventType: "issue.linked", EventIssueID: removed.ID, FromShortID: removed.ShortID,
			FromUID: removed.UID, ToShortID: kept.ShortID, ToUID: kept.UID, Actor: "new-actor"})
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, binding)
	require.NoError(t, err)
	local, err := store.KeepFederationEventLocal(ctx, project.ID, event.ID)
	require.NoError(t, err)
	require.True(t, local)
	// Prime both durable projections. A failed reset must roll back the
	// trigger invalidations and cascading deletes with the event log.
	tx, err := store.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	batch, err := db.PrepareIssueFoldBatch(ctx, tx, project.ID, []string{removed.UID}, nil, scanFederationFoldEvents)
	require.NoError(t, err)
	require.NotNil(t, batch)
	require.NoError(t, batch.Save(ctx, tx))
	require.NoError(t, tx.Commit())
	checkDurable := func(expected int) {
		t.Helper()
		var folds, operations, candidates int
		require.NoError(t, store.QueryRowContext(ctx, `SELECT
 (SELECT COUNT(*) FROM federation_issue_folds WHERE issue_uid=?),
 (SELECT COUNT(*) FROM federation_link_operations WHERE event_uid=?),
 (SELECT COUNT(*) FROM federation_link_candidates WHERE event_uid=?)`, removed.UID, edge.UID, edge.UID).Scan(&folds, &operations, &candidates))
		require.Equal(t, expected, folds)
		require.Equal(t, expected, operations)
		require.Equal(t, expected, candidates)
	}
	checkDurable(1)
	before, err := store.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	// Fail after the transaction has cleared projection rows and advanced the cursor.
	_, err = store.ExecContext(ctx, `CREATE TRIGGER interrupt_reset AFTER UPDATE OF replay_horizon_event_id ON federation_bindings
 WHEN NEW.replay_horizon_event_id=9 BEGIN SELECT RAISE(ABORT,'interrupt reset'); END`)
	require.NoError(t, err)
	require.ErrorContains(t, store.ResetFederatedProject(ctx, project.ID, 9, 8), "interrupt reset")
	require.NoError(t, store.Close())

	store = open()
	checkDurable(1)
	rolledBack, err := store.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	require.Equal(t, before.PullCursorEventID, rolledBack.PullCursorEventID)
	require.Equal(t, before.ReplayHorizonEventID, rolledBack.ReplayHorizonEventID)
	_, err = store.IssueByUID(ctx, removed.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	// Interleave a newly accepted retention marker after the read snapshot
	// but before publication. The writer must discard the stale fold.
	prepared, err := db.PrepareRetainedResetFold(ctx, store, project.ID, scanFederationFoldEvents)
	require.NoError(t, err)
	local, err = store.KeepFederationEventLocal(ctx, project.ID, comment.ID)
	require.NoError(t, err)
	require.True(t, local)
	require.NoError(t, store.resetFederatedProject(prepared, project.ID, 11, 10))
	require.NoError(t, store.Close())

	store = open()
	checkDurable(0)
	after, err := store.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	require.Equal(t, int64(10), after.PullCursorEventID)
	require.Equal(t, int64(11), after.ReplayHorizonEventID)
	_, err = store.IssueByUID(ctx, removed.UID, db.IncludeDeletedYes)
	require.ErrorIs(t, err, db.ErrNotFound)
	restored, err := store.IssueByUID(ctx, kept.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, kept.Title, restored.Title)
	comments, err := store.CommentsByIssue(ctx, restored.ID)
	require.NoError(t, err)
	require.Len(t, comments, 1)
	require.Equal(t, "kept during preparation", comments[0].Body)
}

func TestLifecycleSparseRetentionPageBudget(t *testing.T) {
	ctx := t.Context()
	store, _ := seedFederationFoldMoves(t, 500, 0)
	project, err := store.ProjectByName(ctx, "source-project")
	require.NoError(t, err)
	prefix := db.FederationAcknowledgedEventPrefix + project.UID
	const kept = "00000000000000000000000001"
	const ignored = "00000000000000000000000002"
	_, err = store.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES
 (?, 'local'), (?, '1'), (?, 'local')`, prefix+"."+kept, prefix+"."+ignored, prefix+"X"+ignored)
	require.NoError(t, err)
	conn := pageCountingConn(t, store)
	for _, analyzed := range []bool{false, true} {
		if analyzed {
			_, err := conn.ExecContext(ctx, "ANALYZE")
			require.NoError(t, err)
		}
		var retained []db.FoldEvent
		cronPullPageFetches(t, conn, true)
		_, err := db.PrepareRetainedResetFold(ctx, conn, project.ID, func(rows *sql.Rows) ([]db.FoldEvent, error) {
			events, err := scanFederationFoldEvents(rows)
			retained = events
			return events, err
		})
		pages := cronPullPageFetches(t, conn, false)
		require.NoError(t, err)
		require.Len(t, retained, 1)
		require.Equal(t, kept, retained[0].UID)
		require.Less(t, pages, 100, "a single retained marker should seek its event, analyzed=%v", analyzed)
	}
}
