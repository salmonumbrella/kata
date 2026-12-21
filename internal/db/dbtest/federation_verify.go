package dbtest

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

// BenchmarkVerifyFederation compares clean verification with reading and
// folding the same retained project history in a read-only transaction.
func BenchmarkVerifyFederation(b *testing.B, open func(testing.TB) IssueFoldFixture, history func(context.Context, *sql.Tx, int64) ([]db.FoldEvent, error)) {
	for _, updates := range []int{10, 1000} {
		b.Run(fmt.Sprintf("updates=%d", updates), func(b *testing.B) {
			f := open(b)
			store, ok := f.Store.(db.Storage)
			require.True(b, ok)
			ctx, id := b.Context(), f.Project.ID
			_, err := store.EnableProjectFederation(ctx, id, "worker")
			require.NoError(b, err)
			tx, scope, _ := f.seed(b, 1, updates)
			require.NoError(b, tx.Commit())
			require.NoError(b, store.MaterializeFederatedProject(ctx, id))
			expectedTitle := fmt.Sprintf("item-0-%d", updates+3)
			allow := func(context.Context, int64) error { return nil }

			b.Run("full-fold", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					read, err := f.Store.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
					if err != nil {
						b.Fatal(err)
					}
					events, err := history(ctx, read, id)
					closeErr := read.Rollback()
					if err != nil || closeErr != nil {
						b.Fatalf("read history: %v, rollback: %v", err, closeErr)
					}
					if db.FoldEvents(events).Issues[scope[0]].Title != expectedTitle {
						b.Fatal("full fold missed the last update")
					}
				}
				b.ReportMetric(float64(updates), "updates/op")
			})
			b.Run("verify", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					report, err := store.VerifyFederation(ctx, id, false, false, allow)
					if err != nil || len(report.Projects) != 1 || len(report.Drift) != 0 || report.Repaired {
						b.Fatalf("expected one clean project without repair, got %+v, err=%v", report, err)
					}
				}
				b.ReportMetric(float64(updates), "updates/op")
				b.ReportMetric(0, "drifted-tables/op")
			})
		})
	}
}
