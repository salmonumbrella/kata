package daemon

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/pagination"
)

func TestListPageHashPreservesCallerFilters(t *testing.T) {
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	params := db.ListAllIssuesParams{AllowedProjectIDs: []int64{2, 1, 2}}
	hash := listPageHash(ServerConfig{DB: store}, "global-list", params)
	require.Equal(t, []int64{2, 1, 2}, params.AllowedProjectIDs)
	equivalent := db.ListAllIssuesParams{AllowedProjectIDs: []int64{1, 2}}
	require.Equal(t, hash, listPageHash(ServerConfig{DB: store}, "global-list", equivalent))
}

func TestListMetadataCursorCompatibility(t *testing.T) {
	// Existing cursors fingerprinted these three fields for each filter.
	type legacyFilter struct {
		Key      string
		Value    string
		HasValue bool
	}
	legacy := []legacyFilter{{Key: "a"}, {Key: "b", Value: "true", HasValue: true}}
	filters := []db.MetaFilter{{Key: "a"}, {Key: "b", Value: "true", HasValue: true}}
	require.Equal(t, pagination.Fingerprint(legacy), pagination.Fingerprint(filters))

	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	hash := func(meta ...db.MetaFilter) string {
		return listPageHash(ServerConfig{DB: store}, "global-list", db.ListAllIssuesParams{Meta: meta})
	}
	str := filters[1]
	boolean := str
	boolean.Boolean = true
	require.NotEqual(t, hash(str), hash(boolean))
	require.Equal(t, hash(str, boolean), hash(boolean, str))
}
