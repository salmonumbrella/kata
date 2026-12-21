package dbtest

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/uid"
)

// IssueFoldFixture uses the store's actual scanner and retained scoped replay
// query. Synthetic events stay in a disposable transaction.
type IssueFoldFixture struct {
	Store interface {
		BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error)
		InstanceUID() string
	}
	Project db.Project
	Scan    func(*sql.Rows) ([]db.FoldEvent, error)
	History func(context.Context, *sql.Tx, int64, []string) ([]db.FoldEvent, error)
}

func (f IssueFoldFixture) seed(t testing.TB, width, depth int) (*sql.Tx, []string, func(int, int, string)) {
	t.Helper()
	ctx := t.Context()
	tx, err := f.Store.BeginTx(ctx, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash)
 VALUES($1,$2,$3,$4,$5,$6,'worker',$7,$8,0,$9)`)
	require.NoError(t, err)
	t.Cleanup(func() { _ = stmt.Close() })
	scope := make([]string, width)
	put := func(i, clock int, kind string) {
		t.Helper()
		event, err := uid.New()
		require.NoError(t, err)
		_, err = stmt.ExecContext(ctx, event, f.Store.InstanceUID(), f.Project.ID, f.Project.Name, scope[i], kind, fmt.Sprintf(`{"title":"item-%d-%d"}`, i, clock), clock, strings.Repeat("a", 64))
		require.NoError(t, err)
	}
	for i := range width {
		scope[i], err = uid.New()
		require.NoError(t, err)
		put(i, 1, "issue.created")
		for j := range depth {
			put(i, 4+j, "issue.updated")
		}
	}
	batch, err := db.PrepareIssueFoldBatch(ctx, tx, f.Project.ID, scope, nil, f.Scan)
	require.NoError(t, err)
	require.NotNil(t, batch)
	require.NoError(t, batch.Save(ctx, tx))
	return tx, scope, put
}

// CheckIssueFoldPage exercises a full SQL chunk and a partial one. Each
// receives delayed clocks and should reread only the affected histories.
func (f IssueFoldFixture) CheckIssueFoldPage(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	tx, scope, put := f.seed(t, 502, 1)
	slices.Sort(scope) // The production chunk boundary is in UID order.
	for i := range scope {
		put(i, 8, "issue.updated")
	}
	for pass := range 2 {
		if pass == 1 {
			put(1, 2, "issue.updated")
			put(500, 3, "issue.updated")
			put(5, 9, "issue.updated")
			put(501, 9, "issue.updated")
		}
		var reads []int
		batch, err := db.PrepareIssueFoldBatch(ctx, tx, f.Project.ID, scope, nil, func(rows *sql.Rows) ([]db.FoldEvent, error) {
			events, err := f.Scan(rows)
			reads = append(reads, len(events))
			return events, err
		})
		require.NoError(t, err)
		require.NotNil(t, batch)
		if pass == 0 {
			require.Equal(t, []int{500, 2}, reads)
		} else {
			require.Equal(t, []int{2, 4, 2, 4}, reads)
		}
		all, err := f.History(ctx, tx, f.Project.ID, scope)
		require.NoError(t, err)
		require.Equal(t, db.FoldEvents(all), batch.Projection)
		require.NoError(t, batch.Save(ctx, tx))
	}
	var count int
	require.NoError(t, tx.QueryRowContext(ctx, `SELECT count(*) FROM federation_issue_folds f WHERE covered_id=(SELECT MAX(id) FROM events WHERE issue_uid=f.issue_uid)`).Scan(&count))
	require.Equal(t, len(scope), count)

	// SQLite prepares pending hub events before insertion. Exercise that
	// ordering separately from the already-stored log above.
	pending := []db.FoldEvent{
		{UID: "pending-b", ProjectUID: f.Project.UID, IssueUID: scope[4], Type: "issue.updated", HLCPhysicalMS: 11, Payload: []byte(`{"title":"b"}`)},
		{UID: "pending-a", ProjectUID: f.Project.UID, IssueUID: scope[0], Type: "issue.updated", HLCPhysicalMS: 10, Payload: []byte(`{"title":"a"}`)},
	}
	batch, err := db.PrepareIssueFoldBatch(ctx, tx, f.Project.ID, scope, pending, f.Scan)
	require.NoError(t, err)
	require.NotNil(t, batch)
	require.Len(t, batch.Events, 2)
	all, err := f.History(ctx, tx, f.Project.ID, scope)
	require.NoError(t, err)
	require.Equal(t, db.FoldEvents(append(all, pending...)), batch.Projection)

	put(0, 12, "issue.moved")
	batch, err = db.PrepareIssueFoldBatch(ctx, tx, f.Project.ID, scope[:1], nil, f.Scan)
	require.NoError(t, err)
	require.Nil(t, batch, "a move after checkpointing must use relocation-aware replay")
}

// BenchmarkIssueFoldPage compares a fixed eight-issue page against retained
// replay on exactly the same log. Neither timed loop inserts events. The
// checkpoint loop includes encoding, and excludes persistence and row diffs.
func (f IssueFoldFixture) BenchmarkIssueFoldPage(b *testing.B) {
	for _, depth := range []int{10, 100, 1000} {
		b.Run(fmt.Sprintf("history-per-issue=%d", depth), func(b *testing.B) {
			tx, scope, put := f.seed(b, 8, depth)
			ctx := b.Context()
			for i := range scope {
				put(i, depth+5, "issue.updated")
			}
			all, err := f.History(ctx, tx, f.Project.ID, scope)
			require.NoError(b, err)
			expected := db.FoldEvents(all)
			candidate, err := db.PrepareIssueFoldBatch(ctx, tx, f.Project.ID, scope, nil, f.Scan)
			require.NoError(b, err)
			require.NotNil(b, candidate)
			require.Len(b, candidate.Events, len(scope))
			require.Equal(b, expected, candidate.Projection)
			b.Run("checkpoint", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					page, err := db.PrepareIssueFoldBatch(ctx, tx, f.Project.ID, scope, nil, f.Scan)
					if err != nil || page == nil {
						b.Fatalf("checkpoint unavailable (%v)", err)
					}
				}
				b.ReportMetric(float64(len(candidate.Events)), "events/op")
			})
			b.Run("retained", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					history, err := f.History(ctx, tx, f.Project.ID, scope)
					if err != nil {
						b.Fatal(err)
					}
					if len(db.FoldEvents(history).Issues) != len(scope) {
						b.Fatal("incomplete retained replay")
					}
				}
				b.ReportMetric(float64(len(all)), "events/op")
			})
		})
	}
}
