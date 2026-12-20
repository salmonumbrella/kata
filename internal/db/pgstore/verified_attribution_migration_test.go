package pgstore_test

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/testenv"
)

// Existing events remain intact and acquire no attribution when schema 62 upgrades.
func TestVerifiedAttributionMigrationUpgradeVersion62(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	pgstore.ParallelTestSlot(t)
	ctx := t.Context()
	dsn, cleanup := testenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)
	const schema = "verified_attribution_upgrade"
	store, err := pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{Schema: schema, SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	project, err := store.CreateProject(ctx, "synthetic-project")
	require.NoError(t, err)
	seedProjectHistory(t, store, project, 3)
	require.NoError(t, store.Close())
	admin, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })
	_, err = admin.ExecContext(ctx, `DROP INDEX verified_attribution_upgrade.idx_events_model_lookup_due;
ALTER TABLE verified_attribution_upgrade.events DROP COLUMN model_lookup, DROP COLUMN model_lookup_due, DROP COLUMN model, DROP COLUMN harness, DROP COLUMN matched_by;
UPDATE verified_attribution_upgrade.meta SET value='62' WHERE key='schema_version'`)
	require.NoError(t, err)
	upgraded, err := pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{Schema: schema, SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	t.Cleanup(func() { _ = upgraded.Close() })
	version, err := upgraded.SchemaVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, db.CurrentSchemaVersion(), version)
	var count, unattributed int
	err = admin.QueryRowContext(ctx, `SELECT count(*), count(*) FILTER (WHERE model_lookup IS NULL AND model_lookup_due IS NULL AND model IS NULL AND harness IS NULL AND matched_by IS NULL) FROM verified_attribution_upgrade.events`).Scan(&count, &unattributed)
	require.NoError(t, err)
	require.GreaterOrEqual(t, count, 3)
	require.Equal(t, count, unattributed)
	var index string
	err = admin.QueryRowContext(ctx, `SELECT indexdef FROM pg_indexes WHERE schemaname=$1 AND indexname='idx_events_model_lookup_due'`, schema).Scan(&index)
	require.NoError(t, err)
	require.Contains(t, index, "WHERE (model_lookup_due IS NOT NULL)")
}
