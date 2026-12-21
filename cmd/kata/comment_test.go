package main

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
)

func TestPostFollowupCommentFailureRecommendsSafeKeyedRetry(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		http.Error(writer, "temporary failure", http.StatusServiceUnavailable)
	}))
	t.Cleanup(server.Close)

	err := postFollowupCommentWithKey(t.Context(), server.Client(), server.URL,
		1, "abc1", "example-agent", "finished work", "", "close-comment:close-request-1")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "rerun the original kata close command with the same --idempotency-key")
}

func TestComment_AppendsToIssue(t *testing.T) {
	env, dir := setupCLIEnv(t)
	short := createIssueViaHTTP(t, env, dir, "x")

	out := runCLI(t, env, dir, "comment", short, "--body", "looks good")
	assert.True(t, strings.Contains(out, "looks good") || strings.Contains(out, "comment"))
}

func TestComment_MessageShorthandAppendsToIssue(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	short := createIssue(t, env, pid, "x")

	runCLI(t, env, dir, "comment", short, "-m", "looks good")

	issue := fetchIssueViaHTTPWithComments(t, env, pid, short)
	require.Len(t, issue.Comments, 1)
	assert.Equal(t, "looks good", issue.Comments[0].Body)
}

func TestComment_EditUpdatesExistingCommentByUID(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	short := createIssue(t, env, pid, "x")
	runCLI(t, env, dir, "comment", short, "--body", "token=leaked")
	issue := fetchIssueViaHTTPWithComments(t, env, pid, short)
	require.Len(t, issue.Comments, 1)
	commentUID := issue.Comments[0].UID
	require.NotEmpty(t, commentUID)

	out := runCLI(t, env, dir, "comment", "edit", short, commentUID, "--body", "[redacted]")
	assert.True(t, strings.Contains(out, "comment edited") || strings.Contains(out, "comment"))

	updated := fetchIssueViaHTTPWithComments(t, env, pid, short)
	require.Len(t, updated.Comments, 1)
	assert.Equal(t, commentUID, updated.Comments[0].UID)
	assert.Equal(t, "[redacted]", updated.Comments[0].Body)
	assert.NotContains(t, runCLI(t, env, dir, "show", short), "token=leaked")
	assert.Contains(t, runCLI(t, env, dir, "show", short), commentUID)
	assert.Contains(t, runCLI(t, env, dir, "--agent", "show", short), "uid="+commentUID)
}

func TestComment_EditRejectsStaleVersion(t *testing.T) {
	env, dir, _, ref := setupWorkspaceWithIssue(t, "Export settings")
	runCLI(t, env, dir, "comment", ref, "--body", "Export format is CSV. Batch size is 10.")

	show := func() api.CommentOut {
		t.Helper()
		var result api.ShowIssueResponseBody
		out := runCLI(t, env, dir, "show", ref, "--json")
		require.NoError(t, json.Unmarshal([]byte(out), &result))
		require.Len(t, result.Comments, 1)
		got := result.Comments[0]
		require.NotEmpty(t, got.UID)
		require.NotEmpty(t, got.Version, "show --json must include the comment version")
		return got
	}
	edit := func(baseURL string, draft api.CommentOut, body string) (string, string, error) {
		t.Helper()
		ctx := contextWithBaseURL(t.Context(), baseURL)
		return executeRootCaptureWithInput(ctx, t, body, "--workspace", dir, "comment", "edit",
			ref, draft.UID, "--body-stdin", "--json", "--expected-version", draft.Version)
	}

	first, stale := show(), show()
	require.Equal(t, first, stale)

	oldURL, patches := oldDaemonPatchProxy(t, env, "0.146.0")
	for _, blank := range []string{"", "  "} {
		draft := first
		draft.Version = blank
		_, _, err := edit(oldURL, draft, "unsafe")
		assert.Equal(t, "--expected-version must not be blank", requireCLIError(t, err, ExitValidation).Message)
	}
	_, _, err := edit(oldURL, first, "unsafe")
	require.ErrorContains(t, err, "requires daemon API 0.147.0")
	assert.Zero(t, patches.Load())

	out, stderr, err := edit(env.URL, first, strings.Replace(first.Body, "CSV", "JSON", 1))
	require.NoError(t, err, stderr)
	var saved api.CommentResponse
	require.NoError(t, json.Unmarshal([]byte(out), &saved.Body))
	require.True(t, saved.Body.Changed)
	current := show()
	require.Equal(t, first.UID, current.UID)
	require.Equal(t, "Export format is JSON. Batch size is 10.", current.Body)
	require.NotEqual(t, first.Version, current.Version)

	_, stderr, err = edit(env.URL, stale, strings.Replace(stale.Body, "10", "20", 1))
	require.Error(t, err)
	conflict := parseErrorEnvelope(t, []byte(stderr)).Error
	assert.Equal(t, ExitConfirm, conflict.ExitCode)
	assert.Equal(t, "revision_conflict", conflict.Code)
	assert.Contains(t, conflict.Hint, "reload the comment and reapply the edit")
	fresh := show()
	require.Equal(t, current, fresh)

	_, stderr, err = edit(env.URL, fresh, strings.Replace(fresh.Body, "10", "20", 1))
	require.NoError(t, err, stderr)
	assert.Equal(t, "Export format is JSON. Batch size is 20.", show().Body)
}

func TestComment_RelationshipFlagSuggestsEditCommentComposition(t *testing.T) {
	resetRunEEntered(t)
	resetFlags(t)

	_, stderr, err := executeRootCapture(t, t.Context(),
		"comment", "abc4", "--blocks", "d4ex")

	require.Error(t, err)
	assert.Contains(t, stderr, "kata comment does not support --blocks")
	assert.Contains(t, stderr, `kata edit abc4 --blocks d4ex --comment "..."`)
}

func TestComment_AgentOutput(t *testing.T) {
	env, dir := setupCLIEnv(t)
	short := createIssueViaHTTP(t, env, dir, "x")

	out := runCLI(t, env, dir, "--agent", "comment", short, "--body", "looks good")

	assert.Regexp(t, `(?m)^OK comment \S+`, out)
	assert.Contains(t, out, "Comment: appended")
}

func TestComment_MessageAliasAppendsToIssue(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	short := createIssue(t, env, pid, "x")

	runCLI(t, env, dir, "comment", short, "--message", "looks good")

	issue := fetchIssueViaHTTPWithComments(t, env, pid, short)
	require.Len(t, issue.Comments, 1)
	assert.Equal(t, "looks good", issue.Comments[0].Body)
}

func TestComment_MessageAliasIsTheBodyFlag(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	short := createIssue(t, env, pid, "x")
	bodyFile := filepath.Join(t.TempDir(), "body.md")
	require.NoError(t, os.WriteFile(bodyFile, []byte("from file"), 0o600))

	runCLI(t, env, dir, "comment", short, "--body", "first", "--message", "second")
	runCLI(t, env, dir, "comment", short, "--message", "third", "--body", "fourth")
	issue := fetchIssueViaHTTPWithComments(t, env, pid, short)
	require.Len(t, issue.Comments, 2)
	assert.Equal(t, "second", issue.Comments[0].Body)
	assert.Equal(t, "fourth", issue.Comments[1].Body)

	_, out, err := runCLIWithErr(t, env, dir, "comment", short, "--message", "")
	require.Error(t, err)
	assert.Contains(t, out, "comment body is required")

	for _, value := range []string{"x", ""} {
		_, out, err = runCLIWithErr(t, env, dir, "comment", short, "--message", value, "--body-file", bodyFile)
		require.Error(t, err)
		assert.Contains(t, out, "must pass exactly one of")
		_, out, err = runCLIWithErr(t, env, dir, "comment", short, "--message", value, "--body-stdin")
		require.Error(t, err)
		assert.Contains(t, out, "must pass exactly one of")
	}
}

func TestComment_EditAcceptsMessageAlias(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	short := createIssue(t, env, pid, "x")
	runCLI(t, env, dir, "comment", short, "--body", "draft")
	commentUID := fetchIssueViaHTTPWithComments(t, env, pid, short).Comments[0].UID

	runCLI(t, env, dir, "comment", "edit", short, commentUID, "--message", "final")

	updated := fetchIssueViaHTTPWithComments(t, env, pid, short)
	require.Len(t, updated.Comments, 1)
	assert.Equal(t, "final", updated.Comments[0].Body)

	_, out, err := runCLIWithErr(t, env, dir, "comment", "edit", short, commentUID, "--message", "")
	require.Error(t, err)
	assert.Contains(t, out, "comment body is required")
	_, out, err = runCLIWithErr(t, env, dir, "comment", "edit", short, commentUID, "--body", "a", "--message", "b", "--body-stdin")
	require.Error(t, err)
	assert.Contains(t, out, "must pass exactly one of")
}

func TestComment_IdempotencyKeyRetainsOneComment(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	issue := createIssue(t, env, pid, "Review task")
	for range 2 {
		runCLI(t, env, dir, "comment", issue, "--body", "Confirmed result", "--idempotency-key", "cron-result:example-run:complete")
	}
	loaded := fetchIssueViaHTTPWithComments(t, env, pid, issue)
	require.Len(t, loaded.Comments, 1)
	require.Equal(t, "Confirmed result", loaded.Comments[0].Body)
}

func TestComment_ReplayOutput(t *testing.T) {
	for _, mode := range []string{"human", "agent"} {
		t.Run(mode, func(t *testing.T) {
			env, dir, pid := setupCLIWorkspace(t)
			issue := createIssue(t, env, pid, "Review task")
			args := []string{"comment", issue, "-m", "Original note", "--idempotency-key", "note-1"}
			if mode == "agent" {
				args = append([]string{"--agent"}, args...)
			}
			first := runCLI(t, env, dir, args...)
			if mode == "agent" {
				assert.Regexp(t, `(?m)^OK comment \S+\n`, first)
				assert.Contains(t, first, "Comment: appended")
			} else {
				assert.Equal(t, "comment appended", first)
			}
			loaded := fetchIssueViaHTTPWithComments(t, env, pid, issue)
			require.Len(t, loaded.Comments, 1)
			uid := loaded.Comments[0].UID
			for _, edited := range []bool{false, true} {
				if edited {
					runCLI(t, env, dir, "comment", "edit", issue, uid, "-m", "Corrected note")
				}
				out := runCLI(t, env, dir, args...)
				if mode == "agent" {
					assert.Regexp(t, `(?m)^OK comment \S+ changed=false\n`, out)
					assert.Contains(t, out, "Comment: existing comment reused")
				} else {
					assert.Equal(t, "existing comment reused", out)
				}
				var result struct {
					Changed bool `json:"changed"`
					Comment struct {
						UID string `json:"uid"`
					} `json:"comment"`
					Event any `json:"event"`
				}
				jsonOut := runCLI(t, env, dir, "--json", "comment", issue, "-m", "Original note", "--idempotency-key", "note-1")
				require.NoError(t, json.Unmarshal([]byte(jsonOut), &result))
				assert.False(t, result.Changed)
				assert.Equal(t, uid, result.Comment.UID)
				assert.Nil(t, result.Event)
			}
			loaded = fetchIssueViaHTTPWithComments(t, env, pid, issue)
			require.Len(t, loaded.Comments, 1)
			assert.Equal(t, "Corrected note", loaded.Comments[0].Body)
		})
	}
}
