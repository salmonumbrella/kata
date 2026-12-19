package pgstore_test

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/testenv"
)

func TestCronReservationMigration(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	pgstore.ParallelTestSlot(t)
	ctx := t.Context()
	dsn, cleanup := testenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)
	cfg := pgstore.Config{Schema: "reservation_upgrade", SchemaMode: pgstore.SchemaModeBootstrap}
	s, err := pgstore.OpenWithConfig(ctx, dsn, cfg)
	require.NoError(t, err)
	p, err := s.CreateProject(ctx, "existing")
	require.NoError(t, err)
	_, err = s.ExecContext(ctx, `DELETE FROM meta WHERE key=$1`, db.CronOwnerPrefix+p.UID)
	require.NoError(t, err)
	require.NoError(t, s.Close())
	admin, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })
	stampSchemaVersion(ctx, t, admin, cfg.Schema, "62")
	upgraded, err := pgstore.OpenWithConfig(ctx, dsn, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = upgraded.Close() })
	version, err := upgraded.SchemaVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, db.CurrentSchemaVersion(), version)
	_, err = upgraded.CronReservation(ctx, p.ID, p.UID, p.UID, db.CronReservationOptions{})
	require.ErrorIs(t, err, db.ErrCronReservationPending)
	_, err = upgraded.CronReservation(ctx, p.ID, p.UID, p.UID, db.CronReservationOptions{LegacyOwner: true})
	require.ErrorIs(t, err, db.ErrCronReservationAbsent)
}
