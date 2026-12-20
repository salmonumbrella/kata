package pgstore

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestUISnapshotCommentAttributionAuthority(t *testing.T) {
	ParallelTestSlot(t)
	store := openUIStore(t)
	ctx := t.Context()
	source := createUIProject(t, store, "source-project")
	current := createUIProject(t, store, "current-project")
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: source.ID, Author: "worker", Title: "Moved issue"})
	require.NoError(t, err)
	root, rootEvent, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "worker", Body: "Root"})
	require.NoError(t, err)
	reply, replyEvent, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "worker", Body: "Reply", ReplyToUID: root.UID, ReplyKind: "reply"})
	require.NoError(t, err)
	for _, eventUID := range []string{rootEvent.UID, replyEvent.UID} {
		result, err := store.ExecContext(ctx, `UPDATE events SET model_lookup='{"state":"verified"}', model='synthetic-model', harness='synthetic-harness', matched_by='invocation' WHERE uid=$1 AND type='issue.commented'`, eventUID)
		require.NoError(t, err)
		count, err := result.RowsAffected()
		require.NoError(t, err)
		require.EqualValues(t, 1, count)
	}
	_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: source.ID, ToProjectID: current.ID, IfMatchRev: issue.Revision, Actor: "worker"})
	require.NoError(t, err)

	for _, tc := range []struct {
		name   string
		denied string
		want   bool
	}{
		{"both allowed", "", true},
		{"source denied", source.UID, false},
		{"current denied", current.UID, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			readCtx := db.WithProjectAccessReadTransactionCheck(ctx, func(_ context.Context, _ db.Transaction, uid string) error {
				if uid == tc.denied {
					return db.ErrNotFound
				}
				return nil
			})
			snapshot, err := store.ReadUISnapshot(readCtx, db.UISnapshotQuery{View: "all-open", SelectedIssueUID: issue.UID})
			require.NoError(t, err)
			require.Len(t, snapshot.Comments, 2)
			seen := map[string]bool{}
			for _, comment := range snapshot.Comments {
				seen[comment.UID] = true
				if tc.want {
					require.Equal(t, &db.CommentLocalAttribution{CreationIssueID: issue.ID, Model: "synthetic-model", Harness: "synthetic-harness", MatchedBy: "invocation"}, comment.LocalAttribution)
				} else {
					require.Nil(t, comment.LocalAttribution)
				}
			}
			require.True(t, seen[root.UID])
			require.True(t, seen[reply.UID])
		})
	}

	// Without explicit read authority, the full selected graph omits attribution.
	absent, err := store.ReadUISnapshot(ctx, db.UISnapshotQuery{View: "all-open", SelectedIssueUID: issue.UID})
	require.NoError(t, err)
	require.Len(t, absent.Comments, 2)
	for _, comment := range absent.Comments {
		require.Nil(t, comment.LocalAttribution)
	}
	require.Len(t, absent.CommentGraph.Comments, 2)
	for _, row := range absent.CommentGraph.Comments {
		require.Nil(t, row.Comment.LocalAttribution)
	}

	snapshot, err := store.ReadUISnapshot(ctx, db.UISnapshotQuery{View: "all-open"})
	require.NoError(t, err)
	require.Empty(t, snapshot.Comments)
	require.Empty(t, snapshot.CommentGraph.Comments)
}
