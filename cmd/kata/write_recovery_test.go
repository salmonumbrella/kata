package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kit/agenthook"
)

// Lose the response before headers, either discarding the request or letting
// the fixture daemon finish it first. Count both stages of close --comment.
func loseWriteReply(t *testing.T, baseURL, operation string, commit bool, wantWrites int32) string {
	t.Helper()
	target, err := url.Parse(baseURL)
	require.NoError(t, err)
	proxy := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(target) }}
	var writes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Connection", "close")
		var stage string
		switch {
		case strings.HasSuffix(r.URL.Path, "/comments"):
			stage = "comment"
		case strings.HasSuffix(r.URL.Path, "/actions/close"):
			stage = "close"
		}
		if r.Method == http.MethodPost && stage != "" {
			writes.Add(1)
			if stage == operation {
				if commit {
					rec := httptest.NewRecorder()
					proxy.ServeHTTP(rec, r)
					assert.True(t, rec.Code >= 200 && rec.Code < 300, rec.Body.String())
				} else {
					_, _ = io.Copy(io.Discard, r.Body)
				}
				panic(http.ErrAbortHandler)
			}
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(func() {
		server.Close()
		assert.Equal(t, wantWrites, writes.Load())
	})
	return server.URL
}

const recoveryBody = "private-findings"

func checkWriteRecovery(t *testing.T, baseURL, dir, mode, operation, ref string, keyed bool, args ...string) string {
	t.Helper()
	out, stderr, err := runCLIAgainst(t, baseURL, dir, append([]string{mode}, args...)...)
	require.Error(t, err)
	assert.Equal(t, ExitDaemonUnavail, cliErrorForErr(err, true).ExitCode)
	for _, secret := range []string{recoveryBody, "private-key", "private-verdict", "private-test"} {
		assert.NotContains(t, out+stderr, secret)
	}
	var message, hint string
	if mode == "--json" {
		var envelope struct {
			Error struct {
				Kind, Code, Message, Hint string
			}
		}
		require.NoError(t, json.Unmarshal([]byte(stderr), &envelope), stderr)
		assert.Equal(t, "daemon_unavailable", envelope.Error.Kind)
		assert.Equal(t, "daemon_unavailable", envelope.Error.Code)
		message, hint = envelope.Error.Message, envelope.Error.Hint
	} else {
		line, next, _ := strings.Cut(strings.TrimSpace(stderr), "\nHint: ")
		assert.Contains(t, line, "ERR "+args[0]+" daemon_unavailable:")
		_, message, _ = strings.Cut(line, ": ")
		hint = next
	}
	assert.Contains(t, strings.ToLower(message), operation)
	assert.Contains(t, message, ref)
	assert.NotContains(t, hint, "\n")
	assertRecoveryRead(t, hint, "show", "--json", "--workspace", dir, "--", ref)
	assert.NotContains(t, hint, "--agent")
	if keyed {
		assert.Regexp(t, "(7|seven) days", hint)
		for _, term := range []string{"original", "key", "actor", "payload", "precondition", "daemon"} {
			assert.Contains(t, hint, term)
		}
	} else {
		assert.Contains(t, hint, "unresolved")
	}
	if operation == "comment" {
		for _, term := range []string{"author", "teammate", "reply", "comments_truncated", "--since"} {
			assert.Contains(t, hint, term)
		}
		if !keyed {
			assert.Contains(t, hint, "deduplicat")
		}
	} else {
		for _, term := range []string{"issue.status", "issue.closed_reason", "close_event_uid", "close_evidence"} {
			assert.Contains(t, hint, term)
		}
	}
	return message + " " + hint
}

func assertRecoveryRead(t *testing.T, hint string, args ...string) {
	t.Helper()
	commands, err := agenthook.BuildCommand("kata", args...)
	require.NoError(t, err)
	want := commands.POSIX
	if runtime.GOOS == "windows" {
		want = commands.PowerShell
	}
	assert.Contains(t, hint, want+". ")
}

func TestWriteRecoveryReadContext(t *testing.T) {
	for _, mode := range []string{"--agent", "--format=human", "--json"} {
		cmd := newRootCmd()
		const workspace = "example team's workspace"
		require.NoError(t, cmd.ParseFlags([]string{"--daemon", "shared", "--workspace", workspace, mode}))
		transport := &daemonTransportError{method: http.MethodPost, possiblyTransmitted: true, cause: io.EOF}
		issue := resolvedIssueRef{RefForAPI: "abc4", ProjectName: "-example"}
		err := writeRecoveryError(cmd, transport, issue, "comment", false, false)
		hint := cliErrorForErr(err, true).Hint
		assertRecoveryRead(t, hint, "show", "--json", "--daemon", "shared", "--workspace", workspace, "--", "-example#abc4")
	}
}

func TestWriteRecovery(t *testing.T) {
	for _, keyed := range []bool{false, true} {
		for _, operation := range []string{"comment", "close"} {
			for _, paired := range []bool{false, true} {
				t.Run(fmt.Sprintf("keyed=%t/operation=%s/paired=%t", keyed, operation, paired), func(t *testing.T) {
					env, dir, pid, ref := setupWorkspaceWithIssue(t, "review")
					comment := []string{"comment", ref, "--body", recoveryBody}
					closeArgs := []string{"close", ref, "--done", "--message", "private-verdict verified with the focused test suite.", "--test", "private-test"}
					if keyed {
						comment = append(comment, "--idempotency-key", "private-key-comment")
						closeArgs = append(closeArgs, "--idempotency-key", "private-key-close")
					}
					if paired {
						pair := append(closeArgs, "--comment", recoveryBody)
						if operation == "comment" {
							server := loseWriteReply(t, env.URL, "comment", true, 2)
							got := checkWriteRecovery(t, server, dir, "--agent", "comment", "kata#"+ref, keyed, pair...)
							assert.Contains(t, got, "close succeeded")
							assert.Contains(t, got, "close_evidence")
							if keyed {
								assert.Contains(t, got, "--comment")
							}
						} else {
							server := loseWriteReply(t, env.URL, "close", true, 1)
							got := checkWriteRecovery(t, server, dir, "--json", "close", "kata#"+ref, keyed, pair...)
							assert.Contains(t, got, "not sent")
						}
						issue := fetchIssueViaHTTPWithComments(t, env, pid, ref)
						assert.Equal(t, "closed", issue.Issue.Status)
						assert.Equal(t, operation == "comment", len(issue.Comments) == 1)
						if keyed {
							runCLI(t, env, dir, pair...)
						} else if operation == "close" {
							runCLI(t, env, dir, comment...)
						}
					} else {
						for _, args := range [][]string{comment, closeArgs} {
							mode := "--agent"
							if args[0] == operation {
								mode = "--json"
							}
							server := loseWriteReply(t, env.URL, args[0], args[0] == operation, 1)
							wantRef := "kata#" + ref
							if args[0] == "comment" {
								wantRef = ref
							}
							checkWriteRecovery(t, server, dir, mode, args[0], wantRef, keyed, args...)
						}
						var shown showResponseForCLI
						require.NoError(t, json.Unmarshal([]byte(runCLI(t, env, dir, "show", ref, "--json")), &shown))
						assert.Equal(t, operation == "close", shown.Issue.Status == "closed")
						assert.Equal(t, operation == "close", len(shown.CloseEvidence) > 0)
						assert.Equal(t, operation == "comment", len(shown.Comments) == 1)
						if keyed || operation != "comment" {
							runCLI(t, env, dir, comment...)
						}
						if keyed || operation != "close" {
							runCLI(t, env, dir, closeArgs...)
						}
					}
					issue := fetchIssueViaHTTPWithComments(t, env, pid, ref)
					require.Len(t, issue.Comments, 1)
					assert.Equal(t, recoveryBody, issue.Comments[0].Body)
					events, err := env.DB.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: pid, Limit: 100})
					require.NoError(t, err)
					var closes int
					for _, event := range events {
						if event.Type == "issue.closed" {
							closes++
						}
					}
					assert.Equal(t, 1, closes)
				})
			}
		}
	}
}

func TestWriteRecoveryCommentWorkspaceAlias(t *testing.T) {
	env, dir, pid, ref := setupWorkspaceWithIssue(t, "review")
	_, err := env.DB.RenameProject(t.Context(), pid, "current-project")
	require.NoError(t, err)
	replacement, err := env.DB.CreateProject(t.Context(), "kata")
	require.NoError(t, err)
	other := createIssue(t, env, replacement.ID, "replacement issue")
	assert.Contains(t, runCLI(t, env, dir, "show", "--json", "--project", "kata", "--", other), "replacement issue")
	assert.Contains(t, runCLI(t, env, dir, "show", "--json", "--", "kata#"+other), "replacement issue")

	server := loseWriteReply(t, env.URL, "comment", true, 1)
	checkWriteRecovery(t, server, dir, "--json", "comment", ref, false,
		"comment", ref, "--body", recoveryBody)
	assert.Contains(t, runCLI(t, env, dir, "show", "--json", "--workspace", dir, "--", ref), recoveryBody)

	explicit := loseWriteReply(t, env.URL, "comment", false, 1)
	checkWriteRecovery(t, explicit, dir, "--json", "comment", "current-project#"+ref, false,
		"comment", "current-project#"+ref, "--body", recoveryBody)
}

func TestWriteRecoveryThread(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	issue, root := createShowFlagsIssue(t, env, pid, "discussion", "root")
	for i := range 50 {
		_, _, err := env.DB.CreateComment(t.Context(), db.CreateCommentParams{
			IssueID: issue.ID, Author: "tester", Body: fmt.Sprintf("reply %d", i),
			ReplyToUID: root[0].UID, ReplyKind: "reply",
		})
		require.NoError(t, err)
	}
	server := loseWriteReply(t, env.URL, "comment", true, 1)
	checkWriteRecovery(t, server, dir, "--agent", "comment", issue.UID, false,
		"comment", issue.UID, "--reply", root[0].UID, "--body", recoveryBody)
	args := []string{"show", issue.UID, "--thread", root[0].UID, "--json"}
	first := runCLI(t, env, dir, args...)
	var page showResponseForCLI
	require.NoError(t, json.Unmarshal([]byte(first), &page))
	require.True(t, page.CommentsTruncated)
	isRecovered := func(c cliShowComment) bool { return c.Body == recoveryBody }
	assert.False(t, slices.ContainsFunc(page.Comments, isRecovered))
	next := threadNextSince(page, "kata", root[0].UID)
	var nextPage showResponseForCLI
	require.NoError(t, json.Unmarshal([]byte(runCLI(t, env, dir, append(args, "--since", next)...)), &nextPage))
	assert.True(t, slices.ContainsFunc(nextPage.Comments, isRecovered))
}

func TestWriteRecoveryCloseNumericProjectName(t *testing.T) {
	env, _, _ := setupCLIWorkspace(t)
	dir, pid := initLocalBoundWorkspace(t, env, "42")
	require.NotEqual(t, int64(42), pid)
	for _, operation := range []string{"close", "comment"} {
		issue, _ := createShowFlagsIssue(t, env, pid, "review")
		args := []string{"close", issue.UID, "--json", "--done", "--message", "Implemented the requested behavior and verified the result.", "--test", "go test ./..."}
		writes := int32(1)
		if operation == "comment" {
			args = append(args, "--project", "42", "--comment", recoveryBody, "--idempotency-key", "paired")
			writes++
		}
		server := loseWriteReply(t, env.URL, operation, false, writes)
		_, _, err := runCLIAgainst(t, server, dir, args...)
		require.Error(t, err)
		hint := cliErrorForErr(err, true).Hint
		show := []string{"show", "--json", "--project", fmt.Sprint(pid), "--workspace", dir, "--", issue.UID}
		assertRecoveryRead(t, hint, show...)
		assert.Contains(t, runCLI(t, env, dir, show...), issue.UID)
	}
}

func TestWriteRecoveryScope(t *testing.T) {
	env, dir, _ := setupCLIWorkspace(t)
	_, pid := initLocalBoundWorkspace(t, env, "other")
	ref := "other#" + createIssue(t, env, pid, "review")
	server := loseWriteReply(t, env.URL, "close", false, 1)
	args := []string{"close", ref, "--done", "--message", "Implemented the requested behavior and verified the result.", "--test", "go test ./..."}
	checkWriteRecovery(t, server, dir, "--json", "close", ref, false, args...)

	preview := loseWriteReply(t, env.URL, "close", false, 1)
	_, stderr, err := runCLIAgainst(t, preview, dir, append(args, "--dry-run", "--json")...)
	require.Error(t, err)
	assert.NotContains(t, stderr, "close_event_uid")

	unavailable := httptest.NewServer(http.NotFoundHandler())
	unavailable.Close()
	_, stderr, err = runCLIAgainst(t, unavailable.URL, dir, "--agent", "comment", ref, "--body", recoveryBody)
	require.Error(t, err)
	assert.NotContains(t, stderr, "comments_truncated")

	_, stderr, err = runCLIAgainst(t, env.URL, dir, append(args, "--if-match", "999", "--json")...)
	require.Error(t, err)
	assert.NotContains(t, stderr, "close_event_uid")
}
