package sqlitestore_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/db/sqlitestore"
)

func TestUISnapshotGraphReachContract(t *testing.T) {
	t.Parallel()
	dbtest.RunUISnapshotGraphReachContract(t, func(t *testing.T) db.Storage {
		return openUIStore(t)
	})
}

func TestUISnapshotMutationCursorContract(t *testing.T) {
	t.Parallel()
	dbtest.RunUISnapshotMutationCursorContract(t, func(t *testing.T) db.Storage {
		return openUIStore(t)
	})
}

func TestUISnapshotCompletenessContract(t *testing.T) {
	t.Parallel()
	dbtest.RunUISnapshotCompletenessContract(t, func(t *testing.T) db.Storage {
		return openUIStore(t)
	})
}

func TestUISnapshotAuthorityReuseContract(t *testing.T) {
	t.Parallel()
	dbtest.RunUISnapshotAuthorityReuseContract(t, func(t *testing.T) db.Storage {
		return openUIStore(t)
	})
}

func TestUISnapshotSelectedLinkTitleContract(t *testing.T) {
	t.Parallel()
	dbtest.RunUISnapshotSelectedLinkTitleContract(t, func(t *testing.T) db.Storage {
		return openUIStore(t)
	})
}

func TestUISnapshotScopedAuthorityContract(t *testing.T) {
	t.Parallel()
	dbtest.RunUISnapshotScopedAuthorityContract(t, func(t *testing.T) db.Storage {
		return openUIStore(t)
	})
}

func TestUISnapshotProjectAuthorityRelationshipsContract(t *testing.T) {
	t.Parallel()
	dbtest.RunUISnapshotProjectAuthorityRelationshipsContract(t, func(t *testing.T) db.Storage {
		return openUIStore(t)
	})
}

func TestUISnapshotReadyAssignmentExpiryContract(t *testing.T) {
	t.Parallel()
	dbtest.RunUISnapshotReadyAssignmentExpiryContract(t, func(t *testing.T) db.Storage {
		return openUIStore(t)
	})
}

func TestUIReferenceSearchContract(t *testing.T) {
	t.Parallel()
	dbtest.RunUIReferenceSearchContract(t, func(t *testing.T) db.Storage {
		return openUIStore(t)
	})
}

func TestUISnapshotCollectionContract(t *testing.T) {
	t.Parallel()
	dbtest.RunUISnapshotCollectionContract(t, func(t *testing.T) db.Storage {
		return openUIStore(t)
	})
}

func TestUISnapshotClosedPageContract(t *testing.T) {
	t.Parallel()
	dbtest.RunUISnapshotClosedPageContract(t, func(t *testing.T) db.Storage {
		return openUIStore(t)
	})
}

func TestUISnapshotCommentCountContract(t *testing.T) {
	t.Parallel()
	dbtest.RunUISnapshotCommentCountContract(t, func(t *testing.T) db.Storage {
		return openUIStore(t)
	})
}

func TestUISnapshotChildLinkContract(t *testing.T) {
	t.Parallel()
	dbtest.RunUISnapshotChildLinkContract(t, func(t *testing.T) db.Storage {
		return openUIStore(t)
	})
}

func TestUISnapshotDescendantsContract(t *testing.T) {
	t.Parallel()
	dbtest.RunUISnapshotDescendantsContract(t, func(t *testing.T) db.Storage {
		return openUIStore(t)
	})
}

func TestUISnapshotViewScopeContract(t *testing.T) {
	t.Parallel()
	dbtest.RunUISnapshotViewScopeContract(t, func(t *testing.T) db.Storage {
		return openUIStore(t)
	})
}

func TestUISnapshotGraphStatementsContract(t *testing.T) {
	// Not parallel: the test swaps a package-wide driver hook.
	t.Cleanup(sqlitestore.CountStatementsForTest())
	dbtest.RunUISnapshotGraphStatementsContract(t, openUIStore(t))
}

func TestReadUISnapshotPreservesUnresolvedGraphEndpoints(t *testing.T) {
	t.Parallel()
	store := openUIStore(t)
	_, err := store.ExecContext(t.Context(), `PRAGMA foreign_keys = OFF`)
	require.NoError(t, err)
	dbtest.RunUISnapshotUnresolvedGraphContract(t, store, func(statement string) {
		_, err := store.ExecContext(t.Context(), statement)
		require.NoError(t, err)
	})
}

// Imports store closed_at in Go's time text form, so a Done page must order
// closes by instant, not by text, across formats and fractional precisions.
func TestUISnapshotClosedPageOrdersMixedTimestampFormats(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := openUIStore(t)
	project := createProject(ctx, t, store, "example-project")
	uids := map[string]string{}
	for _, closed := range []struct{ name, stamp string }{
		{"ordinary", "2026-10-01T16:00:00.000Z"},
		{"earlier ID", "2026-10-01T17:00:00.500Z"},
		{"finer", "2026-10-01T17:00:00.55Z"},
		{"imported", "2026-10-01 10:00:00.5 -0700 PDT"}, // 17:00:00.5Z, tied at the page boundary.
		{"oldest", "2026-10-01T15:00:00Z"},
	} {
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: closed.name, Author: "user-a"})
		require.NoError(t, err)
		_, err = store.ExecContext(ctx, `UPDATE issues SET status='closed', closed_reason='done', closed_at=? WHERE id=?`, closed.stamp, issue.ID)
		require.NoError(t, err)
		uids[issue.UID] = closed.name
	}
	// An accepted closed issue can lack closed_at; it sorts after every dated close.
	undated, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "undated", Author: "user-a"})
	require.NoError(t, err)
	_, err = store.ExecContext(ctx, `UPDATE issues SET status='closed', closed_reason='done', closed_at=NULL WHERE id=?`, undated.ID)
	require.NoError(t, err)
	uids[undated.UID] = "undated"

	for _, view := range []string{"all-open", "logbook"} {
		t.Run(view, func(t *testing.T) {
			query := db.UISnapshotQuery{View: view, ProjectUID: project.UID, ClosedLimit: 2}
			if view == "all-open" {
				query.Statuses = []string{"all"}
			}
			data, err := store.ReadUISnapshot(ctx, query)
			require.NoError(t, err)
			var names []string
			for _, issue := range data.Issues {
				names = append(names, uids[issue.UID])
			}
			assert.ElementsMatch(t, []string{"finer", "imported"}, names)
			require.NotNil(t, data.ClosedTotal)
			assert.Equal(t, 6, *data.ClosedTotal)
		})
	}
}

func openUIStore(t testing.TB) *sqlitestore.Store {
	t.Helper()
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store
}
