package pgstore_test

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/testenv"
)

func TestFederationLinkUpgrade62(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	pgstore.ParallelTestSlot(t)
	ctx := t.Context()
	dsn, cleanup := testenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)
	cfg := pgstore.Config{Schema: "links_upgrade", SchemaMode: pgstore.SchemaModeBootstrap}
	store, err := pgstore.OpenWithConfig(ctx, dsn, cfg)
	require.NoError(t, err)
	require.NoError(t, store.Close())
	admin, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })
	stampSchemaVersion(ctx, t, admin, cfg.Schema, "62")
	store, err = pgstore.OpenWithConfig(ctx, dsn, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	_, err = store.ExecContext(ctx, `SELECT event_uid FROM federation_link_operations UNION ALL SELECT event_uid FROM federation_link_state`)
	require.NoError(t, err)
}
