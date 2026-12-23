package pgstore_test

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/testenv"
)

func TestLinkHistoryIndexesMigrationUpgradesVersion65(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	pgstore.ParallelTestSlot(t)
	ctx := t.Context()
	dsn, cleanup := testenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)
	config := pgstore.Config{Schema: "link_history_upgrade", SchemaMode: pgstore.SchemaModeBootstrap}
	store, err := pgstore.OpenWithConfig(ctx, dsn, config)
	require.NoError(t, err)
	// A link written before the migration must be indexed by the migration
	// exactly as the triggers index one written after it.
	project, err := store.CreateProject(ctx, "example-workspace")
	require.NoError(t, err)
	from, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "from", Author: "tester"})
	require.NoError(t, err)
	to, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "to", Author: "tester"})
	require.NoError(t, err)
	_, _, err = store.CreateLinkAndEvent(ctx, db.CreateLinkParams{FromIssueID: from.ID, ToIssueID: to.ID, Type: "blocks", Author: "tester"},
		db.LinkEventParams{EventType: "issue.linked", EventIssueID: from.ID, FromShortID: from.ShortID, FromUID: from.UID, ToShortID: to.ShortID, ToUID: to.UID, Actor: "tester"})
	require.NoError(t, err)
	require.NoError(t, store.Close())
	admin, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })
	peers := func() []string {
		t.Helper()
		rows, err := admin.QueryContext(ctx, `SELECT issue_uid || ' ' || event_id FROM link_history_upgrade.event_link_peers ORDER BY 1`)
		require.NoError(t, err)
		defer func() { require.NoError(t, rows.Close()) }()
		var out []string
		for rows.Next() {
			var row string
			require.NoError(t, rows.Scan(&row))
			out = append(out, row)
		}
		require.NoError(t, rows.Err())
		return out
	}
	indexed := peers()
	require.Len(t, indexed, 2, "the link names both of its ends")
	stampSchemaVersion(ctx, t, admin, config.Schema, "65")

	// Opening validates the migrated schema against the canonical indexes.
	store, err = pgstore.OpenWithConfig(ctx, dsn, config)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	version, err := store.SchemaVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, db.CurrentSchemaVersion(), version)
	require.Equal(t, indexed, peers())
}
