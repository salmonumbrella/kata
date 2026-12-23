package pgstore_test

import (
	"testing"
	"time"

	"go.kenn.io/kata/internal/db/pgstore/pgstoretest"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
)

func TestHistoryPageWaitsForReset(t *testing.T) {
	ctx := t.Context()
	dsn, cleanup := pgstoretest.NewDatabase(t, ctx)
	t.Cleanup(cleanup)
	store, err := pgstore.Open(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	project, err := store.CreateProject(ctx, "root-project")
	require.NoError(t, err)
	binding, err := store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", ReplayHorizonEventID: 10, PullCursorEventID: 10, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
	require.NoError(t, err)
	require.NoError(t, store.RequestFederationHistory(ctx, project.ID))
	tx, err := store.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	var pid int
	require.NoError(t, tx.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&pid))
	_, err = tx.ExecContext(ctx, "UPDATE federation_bindings SET replay_horizon_event_id=20 WHERE project_id=$1", project.ID)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, "UPDATE federation_history_backfills SET after_id=0 WHERE project_id=$1", project.ID)
	require.NoError(t, err)
	done := make(chan error, 1)
	page := []db.HistoryEvent{{ID: 1, RemoteEvent: db.RemoteEvent{ProjectUID: project.UID, EventUID: project.UID, OriginInstanceUID: store.InstanceUID(), ProjectName: project.Name, Type: "issue.created", Actor: "tester", Payload: []byte("{}"), CreatedAt: time.Now()}}}
	go func() { done <- store.SaveFederationHistory(ctx, binding, 0, 1, page, "") }()
	//nolint:kennlint // sleeptest: observe PostgreSQL row lock contention.
	require.Eventually(t, func() bool {
		var blocked bool
		err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pg_locks WHERE NOT granted AND $1=ANY(pg_blocking_pids(pid)))", pid).Scan(&blocked)
		return err == nil && blocked
	}, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, tx.Commit())
	require.ErrorContains(t, <-done, "stale history page")
}
