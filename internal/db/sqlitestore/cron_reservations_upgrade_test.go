package sqlitestore_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
)

func TestCronReservationUpgrade(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "kata.db")
	d, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	p, err := d.CreateProject(ctx, "existing")
	require.NoError(t, err)
	_, err = d.ExecContext(ctx, `DROP TABLE cron_reservations; UPDATE meta SET value='62' WHERE key='schema_version'; DELETE FROM meta WHERE key=$1`, db.CronOwnerPrefix+p.UID)
	require.NoError(t, err)
	require.NoError(t, d.Close())
	require.NoError(t, sqlitestore.UpgradeInPlace(ctx, path))
	upgraded, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = upgraded.Close() })
	_, err = upgraded.CronReservation(ctx, p.ID, p.UID, p.UID, db.CronReservationOptions{})
	require.ErrorIs(t, err, db.ErrCronReservationPending)
	_, err = upgraded.CronReservation(ctx, p.ID, p.UID, p.UID, db.CronReservationOptions{LegacyOwner: true})
	require.ErrorIs(t, err, db.ErrCronReservationAbsent)
}
