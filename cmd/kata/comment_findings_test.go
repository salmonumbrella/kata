package main

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestCommentFindingFlagsCLI(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: pid, Title: "Review", Author: "tester"})
	require.NoError(t, err)
	ref := issue.ShortID
	first := runCLI(t, env, dir, "comment", ref, "--finding", "major", "--scope", "internal/parser.go:L10-L20", "--finding-key", "review-r1-1", "-m", "The parser drops the last value.")
	require.Contains(t, first, "comment appended")
	again := runCLI(t, env, dir, "comment", ref, "--finding", "blocker", "--finding-key", "review-r1-1", "-m", "Same finding, later round.")
	require.Contains(t, again, "finding already recorded with this key as major", "a reused key names the stored severity")
	comments, err := env.DB.CommentsByIssue(t.Context(), issue.ID)
	require.NoError(t, err)
	require.Len(t, comments, 1)
	require.Equal(t, db.CommentFinding{FindingSeverity: "major", FindingScope: "internal/parser.go:L10-L20", FindingKey: "review-r1-1"}, comments[0].CommentFinding)

	handle := "c:" + strings.ToLower(comments[0].UID[20:])
	runCLI(t, env, dir, "comment", ref, "--accept-risk", handle, "-m", "Only the offline importer reaches this path, and nobody runs it.")
	comments, err = env.DB.CommentsByIssue(t.Context(), issue.ID)
	require.NoError(t, err)
	require.Len(t, comments, 2)
	require.Equal(t, comments[0].UID, comments[1].ReplyToUID)
	require.Equal(t, "reply", comments[1].ReplyKind)
	require.Equal(t, db.FindingDispositionAcceptedRisk, comments[1].FindingDisposition)
}

func TestCommentFindingFlagsUsage(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want []string
	}{
		{[]string{"comment", "abc4", "--scope", "a.go", "-m", "body"}, []string{"--scope and --finding-key require --finding"}},
		{[]string{"comment", "abc4", "--finding", "nit", "--reply", "c:abc123", "-m", "body"}, []string{"finding", "reply"}},
		{[]string{"comment", "abc4", "--accept-risk", "c:abc123", "--confirm", "c:abc123", "-m", "body"}, []string{"accept-risk", "confirm"}},
	} {
		resetRunEEntered(t)
		resetFlags(t)
		_, stderr, err := executeRootCapture(t, t.Context(), tc.args...)
		require.Error(t, err, tc.args)
		for _, want := range tc.want {
			require.Contains(t, stderr+err.Error(), want, tc.args)
		}
	}
}

func TestCommentFindingFlagsRejectOlderDaemons(t *testing.T) {
	t.Setenv("KATA_TEAMMATE", "")
	for _, args := range [][]string{
		{"comment", "abc1", "--finding", "blocker", "--body", "Finding"},
		{"comment", "abc1", "--accept-risk", "c:abcdef", "--body", strings.Repeat("rationale ", 5)},
	} {
		var commentCalls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/health":
				_ = json.MarshalWrite(w, map[string]any{"ok": true, "api_schema_version": "0.102.0"})
			case "/api/v1/projects/resolve":
				_, _ = w.Write([]byte(`{"project":{"id":1,"name":"example-project","uid":"01HAAAAAAAAAAAAAAAAAAAAAAA"}}`))
			default:
				commentCalls.Add(1)
				http.NotFound(w, r)
			}
		}))
		resetRunEEntered(t)
		resetFlags(t)
		_, _, err := executeRootCapture(t, contextWithBaseURL(t.Context(), server.URL), append([]string{"--project", "example-project"}, args...)...)
		server.Close()
		var cliErr *cliError
		require.ErrorAs(t, err, &cliErr, args)
		require.Equal(t, "daemon_api_too_old", cliErr.Code)
		require.Zero(t, commentCalls.Load())
	}
}

func TestShowFindingsAndCloseWarningCLI(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: pid, Title: "Review", Author: "tester"})
	require.NoError(t, err)
	ref := issue.ShortID
	runCLI(t, env, dir, "comment", ref, "--finding", "nit", "-m", "Rename the helper.")
	runCLI(t, env, dir, "comment", ref, "--finding", "blocker", "--scope", "internal/parser.go:L10", "-m", "The parser drops the last value.")
	runCLI(t, env, dir, "comment", ref, "-m", "A plain note.")
	comments, err := env.DB.CommentsByIssue(t.Context(), issue.ID)
	require.NoError(t, err)
	blocker := "c:" + strings.ToLower(comments[1].UID[20:])

	human := runCLI(t, env, dir, "show", ref, "--findings", "open")
	require.Less(t, strings.Index(human, "The parser drops"), strings.Index(human, "Rename the helper"), "blocker before nit")
	require.Contains(t, human, "blocker finding · open · scope internal/parser.go:L10")
	require.NotContains(t, human, "A plain note.")
	agent := runCLI(t, env, dir, "--agent", "show", ref, "--findings", "all")
	require.Contains(t, agent, "finding_severity")
	require.Contains(t, agent, "finding_status")

	closed := runCLI(t, env, dir, "close", ref, "--done", "--message", "Implemented the example behavior and ran the focused tests.", "--test", "go test ./internal/example")
	require.Contains(t, closed, "closed with 1 open blocker finding(s): "+blocker)
	require.Contains(t, closed, "reopen", "the hint names a step that works on a closed issue")
	jsonOut := runCLI(t, env, dir, "--json", "reopen", ref)
	require.NotContains(t, jsonOut, "open_blocker_findings")
	runCLI(t, env, dir, "comment", ref, "--accept-risk", blocker, "-m", "Only the retired importer reaches this parser path; we keep the risk.")
	open := runCLI(t, env, dir, "show", ref, "--findings", "open")
	require.NotContains(t, open, "The parser drops")
	require.Contains(t, open, "Rename the helper")
	closedAgain := runCLI(t, env, dir, "--json", "close", ref, "--done", "--message", "Implemented the example behavior and ran the focused tests.", "--test", "go test ./internal/example")
	require.NotContains(t, closedAgain, "open_blocker_findings")
}

func TestPlainCommentReplayKeepsAppendedMessage(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: pid, Title: "Notes", Author: "tester"})
	require.NoError(t, err)
	first := runCLI(t, env, dir, "comment", issue.ShortID, "--idempotency-key", "note-1", "-m", "A plain note.")
	require.Contains(t, first, "comment appended")
	replayed := runCLI(t, env, dir, "comment", issue.ShortID, "--idempotency-key", "note-1", "-m", "A plain note.")
	require.NotContains(t, replayed, "finding", "a replayed plain comment is not a finding")
	agent := runCLI(t, env, dir, "--agent", "comment", issue.ShortID, "--idempotency-key", "note-1", "-m", "A plain note.")
	require.NotContains(t, agent, "finding")
}
