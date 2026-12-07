package daemon_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestCommentFindingWriteAndKeyReuse(t *testing.T) {
	h, ts, pid, id := bootstrapProjectWithIssue(t)
	path := issueURL(pid, id, "comments")
	body := map[string]any{"actor": "reviewer", "body": "The parser drops this value.", "finding_severity": "blocker", "finding_scope": " internal/parser.go:L10-L20 ", "finding_key": "review-r1-1"}
	first := postWithHeader(t, ts, path, nil, body)
	requireOK(t, first)
	var created struct {
		Comment db.Comment
		Changed bool
	}
	require.NoError(t, json.Unmarshal(first.body, &created))
	require.True(t, created.Changed)
	require.Equal(t, db.CommentFinding{FindingSeverity: "blocker", FindingScope: "internal/parser.go:L10-L20", FindingKey: "review-r1-1"}, created.Comment.CommentFinding)

	body["body"] = "The same finding from a later review round."
	again := postWithHeader(t, ts, path, nil, body)
	requireOK(t, again)
	var reused struct {
		Comment db.Comment
		Changed bool
	}
	require.NoError(t, json.Unmarshal(again.body, &reused))
	require.False(t, reused.Changed)
	require.Equal(t, created.Comment.UID, reused.Comment.UID)
	comments, err := h.DB().CommentsByIssue(t.Context(), id)
	require.NoError(t, err)
	require.Len(t, comments, 1, "a reused key must not add a comment")

	for _, bad := range []map[string]any{
		{"actor": "reviewer", "body": "Bad", "finding_severity": "critical"},
		{"actor": "reviewer", "body": "Bad", "finding_severity": "nit", "finding_scope": "a.go:9-3"},
		{"actor": "reviewer", "body": "Bad", "finding_scope": "a.go"},
	} {
		require.Equal(t, 400, postWithHeader(t, ts, path, nil, bad).status, bad)
	}

	handle := "c:" + strings.ToLower(created.Comment.UID[20:])
	accept := map[string]any{"actor": "owner", "body": "Too short.", "reply_to": handle, "kind": "reply", "finding_disposition": "accepted_risk"}
	require.Equal(t, 400, postWithHeader(t, ts, path, nil, accept).status)
	accept["kind"] = "confirm"
	accept["body"] = "The parser path only runs in the offline importer, which nobody uses."
	require.Equal(t, 400, postWithHeader(t, ts, path, nil, accept).status, "accepted risk must be a plain reply")
	accept["kind"] = "reply"
	accepted := postWithHeader(t, ts, path, nil, accept)
	requireOK(t, accepted)
	require.Contains(t, string(accepted.body), `"finding_disposition":"accepted_risk"`)
}
