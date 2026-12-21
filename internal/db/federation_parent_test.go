package db

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFederationParentScope(t *testing.T) {
	change := testEvent("issue.links_changed", 1, `{"parent_set_uid":"second","related_added_uids":["a"], "blocked_by_removed_uids":["b"]}`)
	change.IssueUID = "child"
	reversed := testEvent("issue.unlinked", 2, `{"from_uid":"old","to_uid":"third","type":"parent","link_from_uid":"third","link_to_uid":"old"}`)
	reversed.IssueUID = "old"
	scope := FederationLinkScopeFor([]FoldEvent{change, reversed})
	require.True(t, scope.Contains(FoldLinkKey{"child", "first", "parent"}))
	require.True(t, scope.Contains(FoldLinkKey{"third", "other", "parent"}))
	require.True(t, scope.Contains(FoldLinkKey{"child", "a", "related"}))
	require.True(t, scope.Contains(FoldLinkKey{"b", "child", "blocks"}))
	require.False(t, scope.Contains(FoldLinkKey{"child", "b", "blocks"}))
	require.False(t, scope.Contains(FoldLinkKey{"child", "c", "related"}))
	for _, kind := range []string{"issue.created", "issue.snapshot", "issue.moved", "issue.restored", "project.author_rewritten"} {
		require.Empty(t, FederationLinkScopeFor([]FoldEvent{change, testEvent(kind, 3, `{}`)}))
	}
}
