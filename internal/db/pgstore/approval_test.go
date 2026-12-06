package pgstore

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestApprovedReadyIgnoresMalformedLegacyMetadata(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	ctx := t.Context()
	dsn, cleanup := testenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)
	store, err := OpenWithConfig(ctx, dsn, Config{Schema: "approval_malformed", SchemaMode: SchemaModeBootstrap})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(ctx, "approval-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "legacy", Author: "author"})
	require.NoError(t, err)
	_, err = store.ExecContext(ctx, `UPDATE issues SET metadata = $1 WHERE id = $2`,
		`{"approval.revision":"not-a-number","approval.stale":"not-a-boolean"}`, issue.ID)
	require.NoError(t, err)
	rows, err := store.ReadyIssues(ctx, project.ID, 0, db.ReadyIssuesFilter{Approved: true})
	require.NoError(t, err)
	require.Empty(t, rows)
	global, err := store.ReadyIssuesGlobal(ctx, 0, db.ReadyIssuesFilter{Approved: true})
	require.NoError(t, err)
	require.Empty(t, global)
}
