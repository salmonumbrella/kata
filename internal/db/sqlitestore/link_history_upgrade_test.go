package sqlitestore_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
)

func TestLinkHistoryIndexesUpgradeVersion65InPlace(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "kata.db")
	store, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	names := []string{"idx_events_link_history", "idx_events_project_level", "event_link_peers", "idx_event_link_peers_event", "event_link_peer_refs", "trg_event_link_peers_insert", "trg_event_link_peers_update", "trg_event_link_peers_delete"}
	definitions := func() []string {
		t.Helper()
		out := make([]string, len(names))
		for i, name := range names {
			require.NoError(t, store.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE name=?`, name).Scan(&out[i]))
		}
		return out
	}
	fresh := definitions()
	// A link written before the upgrade must be indexed by the upgrade exactly
	// as the triggers index one written after it.
	project, err := store.CreateProject(ctx, "example-workspace")
	require.NoError(t, err)
	from, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "from", Author: "tester"})
	require.NoError(t, err)
	to, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "to", Author: "tester"})
	require.NoError(t, err)
	_, _, err = store.CreateLinkAndEvent(ctx, db.CreateLinkParams{FromIssueID: from.ID, ToIssueID: to.ID, Type: "blocks", Author: "tester"},
		db.LinkEventParams{EventType: "issue.linked", EventIssueID: from.ID, FromShortID: from.ShortID, FromUID: from.UID, ToShortID: to.ShortID, ToUID: to.UID, Actor: "tester"})
	require.NoError(t, err)
	peers := func() []string {
		t.Helper()
		rows, err := store.QueryContext(ctx, `SELECT issue_uid || ' ' || event_id FROM event_link_peers ORDER BY 1`)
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
	stampSchemaVersion(ctx, t, store, 65)
	require.NoError(t, store.Close())

	require.NoError(t, sqlitestore.UpgradeInPlace(ctx, path))
	store, err = sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	version, err := store.SchemaVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, db.CurrentSchemaVersion(), version)
	require.Equal(t, fresh, definitions())
	require.Equal(t, indexed, peers())
}
