package pgstore_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/db/pgstore"
)

func TestFederationParentReplay(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres testcontainer")
	}
	pgstore.ParallelTestSlot(t)
	dbtest.RunFederationParentReplay(t, func(t *testing.T) db.Storage {
		store, _ := openConformanceStore(t)
		t.Cleanup(func() { require.NoError(t, store.Close()) })
		return store
	})
}

func BenchmarkFederationParentReplay(b *testing.B) {
	dbtest.BenchmarkFederationParentReplay(b, "event-tuples/op", func(b *testing.B) (db.Storage, func() int64) {
		store, _ := openConformanceStore(b)
		b.Cleanup(func() { require.NoError(b, store.Close()) })
		// Stats flushes apply to the current backend only.
		store.SetMaxOpenConns(1)
		_, err := store.ExecContext(b.Context(), "ALTER TABLE events SET (autovacuum_enabled=false)")
		require.NoError(b, err)
		return store, func() int64 {
			_, err := store.ExecContext(b.Context(), "SELECT pg_stat_force_next_flush()")
			require.NoError(b, err)
			var visited int64
			require.NoError(b, store.QueryRowContext(b.Context(),
				"SELECT seq_tup_read + idx_tup_fetch FROM pg_stat_user_tables WHERE relid = 'events'::regclass").Scan(&visited))
			return visited
		}
	})
}
