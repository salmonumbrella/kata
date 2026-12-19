package sqlitestore_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestUISnapshotCommentAttributionAuthority(t *testing.T) {
	d := openTestDB(t)
	ctx := t.Context()
	source, err := d.CreateProject(ctx, "source-project")
	require.NoError(t, err)
	current, err := d.CreateProject(ctx, "current-project")
	require.NoError(t, err)
	issue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: source.ID, Author: "worker", Title: "Moved issue"})
	require.NoError(t, err)
	root, _, err := d.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "worker", Body: "Root"})
	require.NoError(t, err)
	reply, _, err := d.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "worker", Body: "Reply", ReplyToUID: root.UID, ReplyKind: "reply"})
	require.NoError(t, err)
	for _, uid := range []string{root.UID, reply.UID} {
		_, err = d.ExecContext(ctx, `UPDATE events SET model_lookup='{"state":"verified"}', model='synthetic-model', harness='synthetic-harness', matched_by='invocation' WHERE type='issue.commented' AND json_extract(payload,'$.comment_uid')=?`, uid)
		require.NoError(t, err)
	}
	_, err = d.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: source.ID, ToProjectID: current.ID, IfMatchRev: issue.Revision, Actor: "worker"})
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
			snapshot, err := d.ReadUISnapshot(readCtx, db.UISnapshotQuery{View: "all-open", SelectedIssueUID: issue.UID})
			require.NoError(t, err)
			require.Len(t, snapshot.Comments, 2)
			for _, comment := range snapshot.Comments {
				if tc.want {
					require.Equal(t, &db.CommentLocalAttribution{CreationIssueID: issue.ID, Model: "synthetic-model", Harness: "synthetic-harness", MatchedBy: "invocation"}, comment.LocalAttribution)
				} else {
					require.Nil(t, comment.LocalAttribution)
				}
			}
		})
	}

	// Without explicit read authority, the full selected graph omits attribution.
	absent, err := d.ReadUISnapshot(ctx, db.UISnapshotQuery{View: "all-open", SelectedIssueUID: issue.UID})
	require.NoError(t, err)
	require.Len(t, absent.Comments, 2)
	for _, comment := range absent.Comments {
		require.Nil(t, comment.LocalAttribution)
	}
	require.Len(t, absent.CommentGraph.Comments, 2)
	for _, row := range absent.CommentGraph.Comments {
		require.Nil(t, row.Comment.LocalAttribution)
	}

	// A snapshot without a selected issue has no comment authority to hydrate.
	snapshot, err := d.ReadUISnapshot(ctx, db.UISnapshotQuery{View: "all-open"})
	require.NoError(t, err)
	require.Empty(t, snapshot.Comments)
	require.Empty(t, snapshot.CommentGraph.Comments)
}
