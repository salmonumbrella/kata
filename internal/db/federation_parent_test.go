package db

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFederationParentScope(t *testing.T) {
	change := testEvent("issue.links_changed", 1, `{"parent_set_uid":"first","parent_removed_uid":"old"}`)
	change.IssueUID = "00000000000000000000000001"
	reversed := testEvent("issue.unlinked", 2, `{"type":"parent","from_uid":"other","to_uid":"00000000000000000000000002","link_from_uid":"00000000000000000000000002","link_to_uid":"other"}`)
	reversed.IssueUID = "other"
	reversed.RelatedIssueUID = "00000000000000000000000002"
	scope := FederationParentScope([]FoldEvent{change, reversed})
	require.Equal(t, []string{"00000000000000000000000001", "00000000000000000000000002"}, scope)

	for _, extra := range []FoldEvent{
		testEvent("issue.links_changed", 3, `{"parent_set_uid":"new","blocks_removed_uids":["peer"]}`),
		testEvent("issue.created", 3, `{}`),
		testEvent("issue.snapshot", 3, `{}`),
		testEvent("issue.moved", 3, `{}`),
		testEvent("project.author_rewritten", 3, `{}`),
		testEvent("issue.linked", 3, `{"type":"related","from_uid":"00000000000000000000000001","to_uid":"peer"}`),
		testEvent("issue.linked", 3, `{"type":"parent","from_uid":"00000000000000000000000003","to_uid":"peer"}`),
	} {
		extra.IssueUID = change.IssueUID
		require.Empty(t, FederationParentScope([]FoldEvent{change, extra}), "%s %s", extra.Type, extra.Payload)
	}
}
