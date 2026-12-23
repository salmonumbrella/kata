package daemon

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/pagination"
)

func TestListPageHashPreservesCallerFiltersAndLegacyCursors(t *testing.T) {
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	params := db.ListAllIssuesParams{AllowedProjectIDs: []int64{2, 1, 2}}
	hash := listPageHash(ServerConfig{DB: store}, "global-list", params)
	require.Equal(t, []int64{2, 1, 2}, params.AllowedProjectIDs)
	equivalent := db.ListAllIssuesParams{AllowedProjectIDs: []int64{1, 2}}
	require.Equal(t, hash, listPageHash(ServerConfig{DB: store}, "global-list", equivalent))

	// Cursors issued before the parent filter used this field order.
	type legacyFilters struct {
		AllowedProjectIDs           []int64
		PriorityUnset, CreatedFirst bool
		After                       *pagination.Position
		ProjectID                   int64
		Status                      string
		Priority, MaxPriority       *int64
		Limit                       int
		OldestFirst, Unowned        bool
		Owner                       string
		Labels, ExcludeLabels       []string
		Meta                        []db.MetaFilter
		AllowedIssueIDs             []int64
		IssueScope                  *db.APITokenScope
	}
	want := pagination.Fingerprint(struct {
		Instance, Route string
		Filters         legacyFilters
	}{store.InstanceUID(), "global-list", legacyFilters{AllowedProjectIDs: []int64{1, 2}}})
	require.Equal(t, want, hash)
}
