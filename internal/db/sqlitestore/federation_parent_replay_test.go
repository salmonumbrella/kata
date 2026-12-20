package sqlitestore_test

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"modernc.org/sqlite"
)

func TestFederationParentReplay(t *testing.T) {
	dbtest.RunFederationParentReplay(t, func(t *testing.T) db.Storage {
		return openTestDB(t)
	})
}

func BenchmarkFederationParentReplay(b *testing.B) {
	dbtest.BenchmarkFederationParentReplay(b, "pages/op", func(b *testing.B) (db.Storage, func() int64) {
		store, path := openTestDBWithPath(b)
		// The write queue hides the page counters. Keep both reads and writes
		// on one physical connection so cache hits and misses cover the push.
		raw, err := sql.Open("sqlite", path+"?_pragma=foreign_keys(1)")
		require.NoError(b, err)
		b.Cleanup(func() { require.NoError(b, raw.Close()) })
		raw.SetMaxOpenConns(1)
		return store.WithSinglePoolForTest(raw), func() int64 {
			conn, err := raw.Conn(b.Context())
			require.NoError(b, err)
			defer func() { require.NoError(b, conn.Close()) }()
			var total int64
			require.NoError(b, conn.Raw(func(driver any) error {
				for _, op := range []sqlite.DBStatusOp{sqlite.DBStatusCacheHit, sqlite.DBStatusCacheMiss} {
					n, _, err := driver.(sqlite.DBStatus).Status(op, false)
					if err != nil {
						return err
					}
					total += int64(n)
				}
				return nil
			}))
			return total
		}
	})
}
