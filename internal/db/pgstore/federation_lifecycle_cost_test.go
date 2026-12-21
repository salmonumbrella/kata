package pgstore_test

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
)

type lifecyclePlanReader struct {
	*sql.Tx
	plans []struct{ Plan federationPagePlan }
}

func (r *lifecyclePlanReader) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	var raw []byte
	//nolint:gosec // G202: The store supplies the SQL and binds all values separately.
	if err := r.QueryRowContext(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+query, args...).Scan(&raw); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &r.plans); err != nil {
		return nil, err
	}
	return r.Tx.QueryContext(ctx, query, args...)
}

func TestLifecycleSparseRetentionRowBudget(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres testcontainer")
	}
	pgstore.ParallelTestSlot(t)
	ctx := t.Context()
	store, _, _, _ := seedReadFederationQuiet(t, 500)
	project, err := store.ProjectByName(ctx, "busy-project")
	require.NoError(t, err)
	_, err = store.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES ($1,'local')`,
		db.FederationAcknowledgedEventPrefix+project.UID+".00000000000000000000000001")
	require.NoError(t, err)
	_, err = store.ExecContext(ctx, "ANALYZE events")
	require.NoError(t, err)
	tx, err := store.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	reader := &lifecyclePlanReader{Tx: tx}
	var count int
	_, err = db.PrepareRetainedResetFold(ctx, reader, project.ID, func(rows *sql.Rows) ([]db.FoldEvent, error) {
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			count++
		}
		return nil, rows.Err()
	})
	require.NoError(t, err)
	require.Equal(t, 1, count)
	require.Len(t, reader.plans, 1)
	require.Less(t, reader.plans[0].Plan.visitedEvents(), 10.0)
}
