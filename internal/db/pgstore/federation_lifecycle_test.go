package pgstore

import (
	"context"
	"encoding/json/jsontext"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/uid"
)

func TestLifecyclePullRevalidatesAfterConcurrentInsert(t *testing.T) {
	fixture := newFederationGroupFixture(t)
	ctx := t.Context()
	first := fixture.seedIssue(t, fixture.first, 1)
	missing, err := uid.New()
	require.NoError(t, err)
	var calls atomic.Int32
	var second string
	fenced := db.WithTransactionFence(ctx, func(context.Context, db.Transaction) error {
		if calls.Add(1) == 1 {
			// The shared access fence established a serializable snapshot.
			// Another shared writer commits before exclusive publication.
			second = fixture.seedIssue(t, fixture.first, 2)
		}
		return nil
	})
	require.NoError(t, fixture.store.MaterializeFederatedEvents(fenced, fixture.first.ID, []string{missing}))
	require.NotEmpty(t, second)
	_, err = fixture.store.IssueByUID(ctx, first, db.IncludeDeletedNo)
	require.NoError(t, err)
	_, err = fixture.store.IssueByUID(ctx, second, db.IncludeDeletedNo)
	require.NoError(t, err)
}

func TestLifecyclePullCancelBeforePublishThenRetry(t *testing.T) {
	f := newFederationGroupFixture(t)
	ctx := t.Context()
	issue := f.seedIssue(t, f.first, 1)
	missing, err := uid.New()
	require.NoError(t, err)
	cancelCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var attempts int
	canceled := db.WithTransactionFence(cancelCtx, func(ctx context.Context, _ db.Transaction) error {
		attempts++
		if attempts == 2 {
			// The shared transaction has released its read snapshot. Cancel
			// as the exclusive publishing transaction enters its fence.
			cancel()
			return ctx.Err()
		}
		return nil
	})
	require.ErrorIs(t, f.store.MaterializeFederatedEvents(canceled, f.first.ID, []string{missing}), context.Canceled)
	_, err = f.store.IssueByUID(ctx, issue, db.IncludeDeletedYes)
	require.ErrorIs(t, err, db.ErrNotFound)

	attempts = 0
	retry := db.WithTransactionFence(ctx, func(context.Context, db.Transaction) error {
		attempts++
		if attempts == 2 {
			return &pgconn.PgError{Code: "40001"}
		}
		return nil
	})
	require.NoError(t, f.store.MaterializeFederatedEvents(retry, f.first.ID, []string{missing}))
	require.GreaterOrEqual(t, attempts, 3)
	published, err := f.store.IssueByUID(ctx, issue, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.NoError(t, f.store.MaterializeFederatedEvents(ctx, f.first.ID, []string{missing}))
	replayed, err := f.store.IssueByUID(ctx, issue, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, published.Revision, replayed.Revision)
}

func TestLifecycleSnapshotDeletionInvalidatesCheckpoint(t *testing.T) {
	f := newFederationGroupFixture(t)
	ctx := t.Context()
	issue := f.seedIssue(t, f.first, 1)
	local := projectionSnapshotEvent(t, f.first, issue, f.store.InstanceUID(), 2,
		dbtest.IssueDocument(t, issue, jsontext.Value(`{"title":"superseded","author":"remote"}`)))
	inserted, err := f.store.InsertRemoteEvent(ctx, f.first.ID, local)
	require.NoError(t, err)
	require.True(t, inserted)
	page := []string{local.EventUID}
	require.NoError(t, f.store.MaterializeFederatedEvents(ctx, f.first.ID, page))
	var covered int64
	require.NoError(t, f.store.QueryRowContext(ctx, `SELECT covered_id FROM federation_issue_folds WHERE issue_uid=$1`, issue).Scan(&covered))
	require.Positive(t, covered)
	require.NoError(t, f.store.AcknowledgeFederationPush(ctx, f.first.ID, covered, page))
	var count int
	require.NoError(t, f.store.QueryRowContext(ctx, `SELECT COUNT(*) FROM federation_issue_folds WHERE issue_uid=$1`, issue).Scan(&count))
	require.Zero(t, count, "deletion must retire the old checkpoint before the next incremental batch")
	restored, err := f.store.IssueByUID(ctx, issue, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, "seeded", restored.Title)
	require.NoError(t, f.store.AcknowledgeFederationPush(ctx, f.first.ID, covered, page))
	after, err := f.store.IssueByUID(ctx, issue, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, restored.Revision, after.Revision)
}
