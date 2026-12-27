package claimnext

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
)

// Under checks that selection walks the current, visible tree before ranking.
func Under(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	add := func(title string, priority int64, labels ...string) db.Issue {
		t.Helper()
		i, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: title, Author: "author", Priority: &priority, Labels: labels})
		require.NoError(t, err)
		return i
	}
	link := func(child, parent db.Issue) db.Link {
		t.Helper()
		l, err := store.CreateLink(ctx, db.CreateLinkParams{FromIssueID: child.ID, ToIssueID: parent.ID, Type: "parent", Author: "author"})
		require.NoError(t, err)
		return l
	}
	root, outside := add("epic", 1), add("outside", 0)
	child, grand := add("child", 2, "queue", "paused"), add("grandchild", 3, "queue")
	link(child, root)
	edge := link(grand, child)
	p := nextClaim(store, "worker")
	p.Filter = db.ReadyIssuesFilter{UnderUID: root.UID, PriorityFirst: true}
	ready := func(limit int, want ...int64) {
		t.Helper()
		issues, err := store.ReadyIssues(ctx, project.ID, limit, p.Filter)
		require.NoError(t, err)
		var got []int64
		for _, i := range issues {
			got = append(got, i.ID)
		}
		require.Equal(t, want, got)
	}
	ready(0, child.ID, grand.ID)
	ready(1, child.ID)
	p.Filter.Labels, p.Filter.ExcludeLabels = []string{"queue"}, []string{"paused"}
	ready(1, grand.ID)
	p.Filter.Labels, p.Filter.ExcludeLabels = nil, nil
	result, err := store.ClaimNextReady(ctx, project.ID, p)
	require.NoError(t, err)
	require.Equal(t, child.ID, result.Issue.ID)
	p.Filter.Owner = "worker"
	ready(0, child.ID)
	p.Filter.Owner = ""
	p.Filter.Unowned = true
	ready(0, grand.ID)
	require.NoError(t, store.DeleteLinkByID(ctx, edge.ID))
	claimEmpty := func(ctx context.Context) {
		t.Helper()
		empty, err := store.ClaimNextReady(ctx, project.ID, p)
		require.NoError(t, err)
		require.Zero(t, empty)
	}
	claimEmpty(ctx)

	other, err := store.CreateProject(ctx, "other-project")
	require.NoError(t, err)
	bridge := createIssue(t, store, other.ID, "bridge")
	link(bridge, child)
	edge = link(grand, bridge)
	ready(0, grand.ID)
	global, err := store.ReadyIssuesGlobal(ctx, 0, p.Filter)
	require.NoError(t, err)
	require.Len(t, global, 2)
	require.ElementsMatch(t, []int64{grand.ID, bridge.ID}, []int64{global[0].ID, global[1].ID})
	hidden := db.WithAuthorizedProjects(ctx, []string{project.UID})
	claimEmpty(hidden)
	require.NoError(t, store.DeleteLinkByID(ctx, edge.ID))
	_, _, _, err = store.CloseIssue(ctx, bridge.ID, "done", "worker", "completed", nil)
	require.NoError(t, err)
	link(grand, bridge)
	ready(0, grand.ID)
	_, _, _, err = store.SoftDeleteIssue(ctx, bridge.ID, "worker", "duplicate")
	require.NoError(t, err)
	ready(0)
	// The resolved parent itself disappeared before selection.
	p.Filter.UnderUID = bridge.UID
	claimEmpty(ctx)
	for _, issue := range []db.Issue{grand, child, root} {
		_, _, _, err = store.CloseIssue(ctx, issue.ID, "done", "worker", "completed", nil)
		require.NoError(t, err)
	}
	p.Filter = db.ReadyIssuesFilter{}
	ready(0, outside.ID)
	p.Filter.UnderUID = root.UID
	claimEmpty(ctx)
	current, err := store.IssueByID(ctx, outside.ID)
	require.NoError(t, err)
	require.Nil(t, current.Owner)
	return nil
}
