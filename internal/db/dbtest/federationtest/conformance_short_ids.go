package federationtest

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
)

func checkHubShortIDs(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	create := func(uid string) db.Issue {
		t.Helper()
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: project.ID, UID: uid, Title: uid, Author: "tester",
		})
		require.NoError(t, err)
		return issue
	}
	first := create("01ARZ3NDEKTSV4RRFFQ69F2SJ1")
	binding := db.FederationBinding{ProjectID: project.ID, HubProjectUID: project.UID, CreatedAt: time.Now()}
	interrupt := func() error { return context.Canceled }
	// Even without an extended ID, replay must succeed before the binding is marked done.
	require.ErrorIs(t, store.ReconcileHubShortIDHistory(ctx, binding, interrupt), context.Canceled)
	require.NoError(t, store.ReconcileHubShortIDHistory(ctx, binding, func() error { return nil }))
	second := create("01ARZ3NDEKTSV4RRFFQ68F2SJ1")
	require.NoError(t, store.ReconcileHubShortIDHistory(ctx, binding, interrupt))
	binding.CreatedAt = binding.CreatedAt.Add(time.Second)
	require.ErrorIs(t, store.ReconcileHubShortIDHistory(ctx, binding, interrupt), context.Canceled)
	require.ErrorIs(t, store.ReconcileHubShortIDHistory(ctx, binding, interrupt), context.Canceled)
	require.Equal(t, "2sj1", first.ShortID)
	require.Equal(t, "f2sj1", second.ShortID)

	apply := func(ids map[string]string, wantResets int) {
		t.Helper()
		captureCtx, capture := db.WithFederationMoveResetCapture(ctx)
		require.NoError(t, store.ApplyHubShortIDs(captureCtx, project.ID, ids))
		require.Len(t, capture.Resets, wantResets)
	}
	check := func(issue db.Issue, want string) {
		t.Helper()
		got, err := store.IssueByUID(ctx, issue.UID, db.IncludeDeletedYes)
		require.NoError(t, err)
		require.Equal(t, want, got.ShortID)
		require.Greater(t, got.Revision, issue.Revision)
	}

	// The holder's own assignment may be on a later page.
	apply(map[string]string{second.UID: "2sj1"}, 1)
	check(first, "9f2sj1")
	check(second, "2sj1")
	apply(map[string]string{first.UID: "f2sj1"}, 1)
	ids := map[string]string{first.UID: "2sj1", second.UID: "f2sj1"}
	apply(ids, 1)
	apply(ids, 0)
	require.Error(t, store.ApplyHubShortIDs(ctx, project.ID, map[string]string{first.UID: "abcd"}))
	check(first, "2sj1")
	check(second, "f2sj1")
	_, err = store.PurgeIssue(ctx, first.ID, "tester", nil)
	require.NoError(t, err)
	apply(map[string]string{second.UID: "2sj1"}, 0)
	check(second, "f2sj1")
	return nil
}
