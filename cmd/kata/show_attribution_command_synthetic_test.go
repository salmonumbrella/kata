package main

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestShowCommandMovedCommentAndReplyAttributionSynthetic(t *testing.T) {
	env, dir, projectID := setupCLIWorkspace(t)
	source, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: projectID, Title: "Source", Author: "tester"})
	require.NoError(t, err)
	destination, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: projectID, Title: "Destination", Author: "tester"})
	require.NoError(t, err)
	target, targetEvent, err := env.DB.CreateComment(t.Context(), db.CreateCommentParams{IssueID: source.ID, Author: "reviewer", Body: "Original target"})
	require.NoError(t, err)
	moved, movedEvent, err := env.DB.CreateComment(t.Context(), db.CreateCommentParams{IssueID: source.ID, Author: "writer", Body: "Moved evidence"})
	require.NoError(t, err)
	_, err = env.DB.ExecContext(t.Context(), `UPDATE comments SET issue_id=? WHERE uid=?`, destination.ID, moved.UID)
	require.NoError(t, err)
	_, _, err = env.DB.CreateComment(t.Context(), db.CreateCommentParams{IssueID: destination.ID, Author: "responder", Body: "Response", ReplyToUID: target.UID, ReplyKind: "reply"})
	require.NoError(t, err)
	for _, fixture := range []struct{ uid, model string }{{targetEvent.UID, "target-model"}, {movedEvent.UID, "moved-model"}} {
		_, err = env.DB.ExecContext(t.Context(), `UPDATE events SET model_lookup='{"state":"verified"}', model=?, harness='pi', matched_by='window' WHERE uid=?`, fixture.model, fixture.uid)
		require.NoError(t, err)
	}
	output := runCLI(t, env, dir, "show", destination.ShortID)
	require.Contains(t, output, "Moved evidence")
	require.Contains(t, output, "moved-model (pi)")
	require.Contains(t, output, "pi/target-model")
}
