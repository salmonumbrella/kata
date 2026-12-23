package sqlitestore_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
)

func TestUICursorIndexesUpgradeVersion65InPlace(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "kata.db")
	store, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	stampSchemaVersion(ctx, t, store, 65)
	require.NoError(t, store.Close())

	require.NoError(t, sqlitestore.UpgradeInPlace(ctx, path))
	store, err = sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	version, err := store.SchemaVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, db.CurrentSchemaVersion(), version)
	_, err = store.ExecContext(ctx, `INSERT INTO meta(key,value) WITH RECURSIVE r(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM r WHERE n<10000) SELECT 'cron_reservation.' || n, '{}' FROM r`)
	require.NoError(t, err)
	_, err = store.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES ('attribution_ui_reset.a','17'),('project_stream_reset.b','23')`)
	require.NoError(t, err)
	_, err = store.ExecContext(ctx, "ANALYZE meta")
	require.NoError(t, err)
	cursor, err := store.UIEventCursor(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(23), cursor)
	rows, err := store.QueryContext(ctx, "EXPLAIN QUERY PLAN "+db.UIEventCursorSQL)
	require.NoError(t, err)
	defer rows.Close()
	var plan string
	for rows.Next() {
		var detail string
		require.NoError(t, rows.Scan(new(int), new(int), new(int), &detail))
		plan += detail + "\n"
	}
	require.NoError(t, rows.Err())
	require.Contains(t, plan, "idx_meta_attribution_ui_reset")
	require.Contains(t, plan, "idx_meta_project_stream_reset")
}
