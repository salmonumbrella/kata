package sqlitestore_test

import (
	"context"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

// A moved comment retains its creation attribution only when the creation
// event has one candidate and its original project and issue remain readable.
func TestCommentGraphLocalAttributionMove(t *testing.T) {
	d := openTestDB(t)
	ctx := t.Context()
	src, err := d.CreateProject(ctx, "source-project")
	require.NoError(t, err)
	dst, err := d.CreateProject(ctx, "destination-project")
	require.NoError(t, err)
	issue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: src.ID, Author: "worker", Title: "Moved issue"})
	require.NoError(t, err)
	comment, _, err := d.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "worker", Body: "Original"})
	require.NoError(t, err)
	_, err = d.ExecContext(ctx, `UPDATE events SET model_lookup='{"state":"verified"}', model='synthetic-model', harness='synthetic-harness', matched_by='invocation' WHERE type='issue.commented' AND json_extract(payload,'$.comment_uid')=?`, comment.UID)
	require.NoError(t, err)
	_, err = d.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: src.ID, ToProjectID: dst.ID, IfMatchRev: issue.Revision, Actor: "worker"})
	require.NoError(t, err)
	query := db.CommentGraphQuery{ProjectID: dst.ID, SelectedIssueID: issue.ID}
	read := func(projects []string) *db.CommentLocalAttribution {
		readCtx := db.WithAuthorizedProjects(ctx, projects)
		readCtx = db.WithProjectAccessReadTransactionCheck(readCtx, func(_ context.Context, _ db.Transaction, uid string) error {
			if slices.Contains(projects, uid) {
				return nil
			}
			return db.ErrNotFound
		})
		graph, err := d.ReadCommentGraph(readCtx, query)
		require.NoError(t, err)
		require.Len(t, graph.Comments, 1)
		return graph.Comments[0].Comment.LocalAttribution
	}
	require.Equal(t, &db.CommentLocalAttribution{CreationIssueID: issue.ID, Model: "synthetic-model", Harness: "synthetic-harness", MatchedBy: "invocation"}, read([]string{src.UID, dst.UID}))
	require.Nil(t, read([]string{dst.UID}), "destination access alone cannot authorize the creation event")
}

func TestCommentGraphLocalAttributionReply(t *testing.T) {
	d := openTestDB(t)
	ctx := t.Context()
	project, err := d.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	issue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Author: "worker", Title: "Issue"})
	require.NoError(t, err)
	root, _, err := d.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "worker", Body: "Root"})
	require.NoError(t, err)
	reply, _, err := d.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "worker", Body: "Reply", ReplyToUID: root.UID, ReplyKind: "reply"})
	require.NoError(t, err)
	_, err = d.ExecContext(ctx, `UPDATE events SET model_lookup='{"state":"verified"}', model='reply-model', harness='reply-harness', matched_by='invocation' WHERE type='issue.commented' AND json_extract(payload,'$.comment_uid')=?`, reply.UID)
	require.NoError(t, err)
	query := db.CommentGraphQuery{ProjectID: project.ID, SelectedIssueID: issue.ID}
	absent, err := d.ReadCommentGraph(ctx, query)
	require.NoError(t, err)
	require.Len(t, absent.Comments, 2)
	for _, row := range absent.Comments {
		require.Nil(t, row.Comment.LocalAttribution)
	}
	readCtx := syntheticProjectReadAuthority(ctx, project.UID)
	graph, err := d.ReadCommentGraph(readCtx, query)
	require.NoError(t, err)
	require.Len(t, graph.Comments, 2)
	for _, row := range graph.Comments {
		if row.Comment.UID == reply.UID {
			require.Equal(t, &db.CommentLocalAttribution{CreationIssueID: issue.ID, Model: "reply-model", Harness: "reply-harness", MatchedBy: "invocation"}, row.Comment.LocalAttribution)
		} else {
			require.Nil(t, row.Comment.LocalAttribution)
		}
	}
}

func TestCommentGraphLocalAttributionCreationIssueAllowlist(t *testing.T) {
	d := openTestDB(t)
	ctx := t.Context()
	project, err := d.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	issue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Author: "worker", Title: "Visible"})
	require.NoError(t, err)
	creation, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Author: "worker", Title: "Creation"})
	require.NoError(t, err)
	comment, _, err := d.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "worker", Body: "Comment"})
	require.NoError(t, err)
	_, err = d.ExecContext(ctx, `UPDATE events SET issue_uid=?, model_lookup='{"state":"verified"}', model='model', harness='harness', matched_by='invocation' WHERE type='issue.commented' AND json_extract(payload,'$.comment_uid')=?`, creation.UID, comment.UID)
	require.NoError(t, err)
	query := db.CommentGraphQuery{ProjectID: project.ID, SelectedIssueID: issue.ID, AllowedIssueIDs: []int64{issue.ID, creation.ID}}
	readCtx := syntheticProjectReadAuthority(ctx, project.UID)
	graph, err := d.ReadCommentGraph(readCtx, query)
	require.NoError(t, err)
	require.Len(t, graph.Comments, 1)
	require.NotNil(t, graph.Comments[0].Comment.LocalAttribution)
	query.AllowedIssueIDs = []int64{issue.ID}
	graph, err = d.ReadCommentGraph(readCtx, query)
	require.NoError(t, err)
	require.Len(t, graph.Comments, 1)
	require.Nil(t, graph.Comments[0].Comment.LocalAttribution)
}

func TestCommentGraphLocalAttributionDuplicateCandidates(t *testing.T) {
	for _, variant := range []string{"verified", "unlabeled", "unauthorized"} {
		t.Run(variant, func(t *testing.T) {
			d := openTestDB(t)
			ctx := t.Context()
			project, err := d.CreateProject(ctx, "example-project")
			require.NoError(t, err)
			other, err := d.CreateProject(ctx, "other-project")
			require.NoError(t, err)
			issue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Author: "worker", Title: "Issue"})
			require.NoError(t, err)
			comment, _, err := d.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "worker", Body: "Comment"})
			require.NoError(t, err)
			_, err = d.ExecContext(ctx, `UPDATE events SET model_lookup='{"state":"verified"}', model='model', harness='harness', matched_by='invocation' WHERE type='issue.commented' AND json_extract(payload,'$.comment_uid')=?`, comment.UID)
			require.NoError(t, err)
			query := db.CommentGraphQuery{ProjectID: project.ID, SelectedIssueID: issue.ID}
			readCtx := syntheticProjectReadAuthority(db.WithAuthorizedProjects(ctx, []string{project.UID}), project.UID)
			graph, err := d.ReadCommentGraph(readCtx, query)
			require.NoError(t, err)
			require.Len(t, graph.Comments, 1)
			require.NotNil(t, graph.Comments[0].Comment.LocalAttribution)
			projectID := project.ID
			if variant == "unauthorized" {
				projectID = other.ID
			}
			_, err = d.ExecContext(ctx, `INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash,model_lookup,model,harness,matched_by) SELECT '00000000000000000000000001',origin_instance_uid,?,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,'0000000000000000000000000000000000000000000000000000000000000000',CASE WHEN ?='unlabeled' THEN NULL ELSE model_lookup END,model,harness,matched_by FROM events WHERE type='issue.commented' AND json_extract(payload,'$.comment_uid')=?`, projectID, variant, comment.UID)
			require.NoError(t, err)
			graph, err = d.ReadCommentGraph(readCtx, query)
			require.NoError(t, err)
			require.Len(t, graph.Comments, 1)
			require.Nil(t, graph.Comments[0].Comment.LocalAttribution)
		})
	}
}

func syntheticProjectReadAuthority(ctx context.Context, projectUID string) context.Context {
	return db.WithProjectAccessReadTransactionCheck(ctx, func(_ context.Context, _ db.Transaction, uid string) error {
		if uid == projectUID {
			return nil
		}
		return db.ErrNotFound
	})
}
