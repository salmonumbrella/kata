package pgstore_test

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/testenv"
)

func TestUICursorIndexesMigrationUpgradesVersion65(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	pgstore.ParallelTestSlot(t)
	ctx := t.Context()
	dsn, cleanup := testenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)
	config := pgstore.Config{Schema: "cursor_upgrade", SchemaMode: pgstore.SchemaModeBootstrap}
	store, err := pgstore.OpenWithConfig(ctx, dsn, config)
	require.NoError(t, err)
	require.NoError(t, store.Close())
	admin, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })
	stampSchemaVersion(ctx, t, admin, config.Schema, "65")

	// Opening validates the migrated schema against the canonical indexes.
	store, err = pgstore.OpenWithConfig(ctx, dsn, config)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	version, err := store.SchemaVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, db.CurrentSchemaVersion(), version)
	conn, err := admin.Conn(ctx)
	require.NoError(t, err)
	defer func() { require.NoError(t, conn.Close()) }()
	_, err = conn.ExecContext(ctx, "SET search_path TO cursor_upgrade")
	require.NoError(t, err)
	//nolint:kennlint // benchtest: PostgreSQL needs enough unrelated rows to choose the partial indexes over a sequential scan.
	_, err = conn.ExecContext(ctx, `INSERT INTO meta(key,value) SELECT 'cron_reservation.' || n, '{}' FROM generate_series(1,10000) n`)
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES ('attribution_ui_reset.a','17'),('project_stream_reset.b','23')`)
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx, "ANALYZE meta")
	require.NoError(t, err)
	cursor, err := store.UIEventCursor(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(23), cursor)
	rows, err := conn.QueryContext(ctx, "EXPLAIN "+db.UIEventCursorSQL)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var plan string
	for rows.Next() {
		var detail string
		require.NoError(t, rows.Scan(&detail))
		plan += detail + "\n"
	}
	require.NoError(t, rows.Err())
	require.Contains(t, plan, "idx_meta_attribution_ui_reset")
	require.Contains(t, plan, "idx_meta_project_stream_reset")
}
