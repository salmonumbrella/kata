package pgstore_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
)

func TestListAllIssuesMetaBoolIndex(t *testing.T) {
	ctx := t.Context()
	dsn, cleanup := conformanceTemplate.NewDatabase(t, ctx)
	t.Cleanup(cleanup)
	store, err := pgstore.OpenWithConfig(ctx, dsn, conformanceConfig())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	_, err = store.ExecContext(ctx, `INSERT INTO issues(uid, project_id, short_id, title, author, metadata)
 SELECT lpad(n::text,26,'0'), $1, lpad(n::text,6,'0'), 'Issue', 'author',
 CASE WHEN n = 1 THEN '{"flag":true}' ELSE '{}' END FROM generate_series(1, 3000) n`, project.ID)
	require.NoError(t, err)
	_, err = store.ExecContext(ctx, "ANALYZE issues")
	require.NoError(t, err)
	query, args := pgstore.BuildListAllIssuesQueryForTest(ctx, db.ListAllIssuesParams{Meta: []db.MetaFilter{{Key: "flag", Value: "true", Boolean: true, HasValue: true}}})
	rows, err := store.QueryContext(ctx, "EXPLAIN (COSTS OFF) "+query, args...)
	require.NoError(t, err)
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var line string
		require.NoError(t, rows.Scan(&line))
		lines = append(lines, line)
	}
	require.NoError(t, rows.Err())
	require.Contains(t, strings.Join(lines, "\n"), "idx_issues_metadata")
}
