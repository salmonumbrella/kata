package dbtest

import (
	"encoding/json/v2"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func checkCommentFindingPersistence(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Author: "reviewer", Title: "Example issue"})
	require.NoError(t, err)
	other, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Author: "reviewer", Title: "Other issue"})
	require.NoError(t, err)

	params := db.CreateCommentParams{
		IssueID: issue.ID, Author: "reviewer", Body: "The parser drops this value.", ValidateReply: true,
		FindingSeverity: "major", FindingScope: "internal/parser.go:10-20", FindingKey: "review-r1-1",
	}
	finding, event, err := store.CreateComment(ctx, params)
	require.NoError(t, err)
	require.Equal(t, "major", finding.FindingSeverity)
	require.Equal(t, "internal/parser.go:10-20", finding.FindingScope)
	require.Equal(t, "review-r1-1", finding.FindingKey)
	var payload struct {
		Severity string `json:"finding_severity"`
		Scope    string `json:"finding_scope"`
		Key      string `json:"finding_key"`
	}
	require.NoError(t, json.Unmarshal([]byte(event.Payload), &payload))
	require.Equal(t, "major", payload.Severity)
	require.Equal(t, "internal/parser.go:10-20", payload.Scope)
	require.Equal(t, "review-r1-1", payload.Key)

	comments, err := store.CommentsByIssue(ctx, issue.ID)
	require.NoError(t, err)
	require.Len(t, comments, 1)
	require.Equal(t, finding, comments[0])

	// The same key on the same issue names the existing finding; another
	// issue keeps its own key space.
	params.Body = "The parser drops this value again."
	_, _, err = store.CreateComment(ctx, params)
	duplicate, ok := errors.AsType[*db.DuplicateFindingError](err)
	require.True(t, ok, "duplicate key error: %v", err)
	require.Equal(t, finding.UID, duplicate.Comment.UID)
	params.IssueID = other.ID
	_, _, err = store.CreateComment(ctx, params)
	require.NoError(t, err)

	short := db.CreateCommentParams{
		IssueID: issue.ID, Author: "owner", Body: "Accepted.", ValidateReply: true,
		ReplyToUID: finding.UID, ReplyKind: "reply", FindingDisposition: db.FindingDispositionAcceptedRisk,
	}
	_, _, err = store.CreateComment(ctx, short)
	require.ErrorIs(t, err, db.ErrCommentReplyInvalid)
	plain, _, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "owner", Body: "Not a finding"})
	require.NoError(t, err)
	accepted := short
	accepted.Body = "The parser path only runs in the offline importer, which nobody uses."
	accepted.ReplyToUID = plain.UID
	_, _, err = store.CreateComment(ctx, accepted)
	require.ErrorIs(t, err, db.ErrCommentReplyInvalid, "accepted risk must target a finding")
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "owner", Body: "A plain reply first", ValidateReply: true, ReplyToUID: finding.UID, ReplyKind: "reply"})
	require.NoError(t, err)
	accepted.ReplyToUID = finding.UID
	reply, _, err := store.CreateComment(ctx, accepted)
	require.NoError(t, err, "a plain reply by the same author must not block accepting the risk")
	require.Equal(t, db.FindingDispositionAcceptedRisk, reply.FindingDisposition)

	exported, err := collectExport(store.ExportComments(ctx, db.ExportFilter{ProjectID: &project.ID}))
	require.NoError(t, err)
	byUID := map[string]db.CommentExport{}
	for _, comment := range exported {
		byUID[comment.UID] = comment
	}
	require.Equal(t, "major", byUID[finding.UID].FindingSeverity)
	require.Equal(t, "internal/parser.go:10-20", byUID[finding.UID].FindingScope)
	require.Equal(t, "review-r1-1", byUID[finding.UID].FindingKey)
	require.Equal(t, db.FindingDispositionAcceptedRisk, byUID[reply.UID].FindingDisposition)

	for _, bad := range []db.CreateCommentParams{
		{IssueID: issue.ID, Author: "reviewer", Body: "Bad severity", FindingSeverity: "critical"},
		{IssueID: issue.ID, Author: "reviewer", Body: "Reply finding", ReplyToUID: plain.UID, ReplyKind: "reply", FindingSeverity: "nit"},
		{IssueID: issue.ID, Author: "reviewer", Body: "Reversed scope", FindingSeverity: "nit", FindingScope: "a.go:9-3"},
	} {
		_, _, err = store.CreateComment(ctx, bad)
		require.ErrorIs(t, err, db.ErrCommentReplyInvalid, bad.Body)
	}
	return nil
}
