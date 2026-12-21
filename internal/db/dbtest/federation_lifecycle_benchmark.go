package dbtest

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

type lifecycleBenchmarkStore interface {
	db.Storage
	BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// BenchmarkFederationLifecycleFold pairs identical retained histories. ns/op
// includes the speculative read and fold on every prepared iteration. The
// writer reserves the reset cursor and rereads authoritative history, then
// rolls back so neither case times projection publication or a durable commit.
func BenchmarkFederationLifecycleFold(
	b *testing.B,
	store lifecycleBenchmarkStore,
	scan func(*sql.Rows) ([]db.FoldEvent, error),
	reserve func(context.Context, db.Transaction, int64) error,
	read func(context.Context, *sql.Tx, int64) ([]db.FoldEvent, error),
) {
	for _, updates := range []int{10, 1000} {
		b.Run(fmt.Sprintf("updates=%d", updates), func(b *testing.B) {
			project, issue := seedLifecycleHistory(b, store, updates)
			ctx := b.Context()
			// A silent speculative read failure or an extra catalog event
			// would otherwise turn this into two fresh folds.
			var predicted []db.FoldEvent
			prepared, err := db.PrepareRetainedResetFold(ctx, store, project.ID, func(rows *sql.Rows) ([]db.FoldEvent, error) {
				events, err := scan(rows)
				predicted = events
				return events, err
			})
			require.NoError(b, err)
			require.Len(b, predicted, updates+1)
			tx, err := store.BeginTx(ctx, nil)
			require.NoError(b, err)
			actual, err := read(ctx, tx, project.ID)
			require.NoError(b, tx.Rollback())
			require.NoError(b, err)
			require.Equal(b, predicted, actual)
			fresh := db.LifecycleFold(ctx, actual)
			require.Equal(b, issue.Title, fresh.Issues[issue.UID].Title)
			require.Equal(b, fresh, db.LifecycleFold(prepared, actual))

			for _, mode := range []string{"fresh", "prepared"} {
				b.Run(mode, func(b *testing.B) {
					var writer, fold time.Duration
					b.ReportAllocs()
					for b.Loop() {
						ctx := b.Context()
						if mode == "prepared" {
							next, err := db.PrepareRetainedResetFold(ctx, store, project.ID, scan)
							if err != nil {
								b.Fatal(err)
							}
							ctx = next
						}
						start := time.Now()
						tx, err := store.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
						if err != nil {
							b.Fatal(err)
						}
						if err := reserve(ctx, tx, project.ID); err != nil {
							_ = tx.Rollback()
							b.Fatal(err)
						}
						events, err := read(ctx, tx, project.ID)
						if err != nil {
							_ = tx.Rollback()
							b.Fatal(err)
						}
						foldStart := time.Now()
						projection := db.LifecycleFold(ctx, events)
						fold += time.Since(foldStart)
						if err := tx.Rollback(); err != nil {
							b.Fatal(err)
						}
						writer += time.Since(start)
						if projection.Issues[issue.UID].Title != issue.Title {
							b.Fatal("lost retained update")
						}
					}
					b.ReportMetric(float64(writer.Nanoseconds())/float64(b.N), "writer-ns/op")
					b.ReportMetric(float64(fold.Nanoseconds())/float64(b.N), "writer-fold-ns/op")
				})
			}
		})
	}
}

func seedLifecycleHistory(b *testing.B, store lifecycleBenchmarkStore, updates int) (db.Project, db.Issue) {
	b.Helper()
	ctx := b.Context()
	project, err := store.CreateProject(ctx, fmt.Sprintf("spoke-%d", updates))
	require.NoError(b, err)
	issue, created, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "original", Author: "previous"})
	require.NoError(b, err)
	ids := []int64{created.ID}
	for i := range updates {
		title := fmt.Sprintf("retained update %d", i)
		edited, event, changed, err := store.EditIssue(ctx, db.EditIssueParams{IssueID: issue.ID, Title: &title, Actor: "previous"})
		require.NoError(b, err)
		require.True(b, changed)
		if event == nil {
			b.Fatal("edit produced no retained event")
		}
		ids = append(ids, event.ID)
		issue = edited
	}
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke, Enabled: true, PushEnabled: true,
		HubURL: "https://hub.example", HubProjectID: project.ID, HubProjectUID: project.UID, Actor: "current",
	})
	require.NoError(b, err)
	for _, id := range ids {
		kept, err := store.KeepFederationEventLocal(ctx, project.ID, id)
		require.NoError(b, err)
		require.True(b, kept)
	}
	// Remove non-retained catalog events exactly as a normal reset would.
	require.NoError(b, store.ResetFederatedProject(ctx, project.ID, 2, 1))
	return project, issue
}
