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
	cmd := newEditCmd()
	require.NoError(t, cmd.Flags().Set("comment-idempotency-key", "key"))
	p := projectMutation{api: daemonAPI{ctx: t.Context(), client: server.Client(), baseURL: server.URL}}
	_, err = p.comment(cmd, []byte(`{"issue":{"project_id":1,"uid":"abc1"}}`), "example-agent", "finished work", "scout")
	require.ErrorContains(t, err, "rerun the original command with the same --comment-idempotency-key")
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
			if mode == "agent" {
				assert.Contains(t, first, "Comment-UID: "+uid)
			}
			for _, edited := range []bool{false, true} {
				if edited {
					runCLI(t, env, dir, "comment", "edit", issue, uid, "-m", "Corrected note")
				}
				out := runCLI(t, env, dir, args...)
				if mode == "agent" {
					assert.Regexp(t, `(?m)^OK comment \S+ changed=false\n`, out)
					assert.Contains(t, out, "Comment: existing comment reused")
					assert.Contains(t, out, "Comment-UID: "+uid)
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

func TestAgentFollowupReceipt(t *testing.T) {
	for _, verb := range []string{"edit", "label"} {
		t.Run(verb, func(t *testing.T) {
			env, dir, pid := setupCLIWorkspace(t)
			ref := createIssue(t, env, pid, "Review")
			args := []string{"edit", ref, "--title", "Review"}
			if verb == "label" {
				args = []string{"label", "add", ref, "triage"}
			}
			args = append(args, "--agent", "--comment", "Checked")
			for i := range 2 {
				out := runCLI(t, env, dir, args...)
				notes := fetchIssueViaHTTPWithComments(t, env, pid, ref).Comments
				require.Len(t, notes, i+1)
				assert.Contains(t, out, "Comment: appended")
				assert.Contains(t, out, "Comment-UID: "+notes[i].UID)
				if i == 1 {
					assert.Contains(t, out, "changed=false")
				}
			}
			args = append(args, "--comment-idempotency-key", "check-1")
			first := runCLI(t, env, dir, args...)
			replay := runCLI(t, env, dir, args...)
			notes := fetchIssueViaHTTPWithComments(t, env, pid, ref).Comments
			require.Len(t, notes, 3)
			assert.Contains(t, first, "Comment-UID: "+notes[2].UID)
			assert.Contains(t, replay, "Comment: existing comment reused")
			assert.Contains(t, replay, "Comment-UID: "+notes[2].UID)
		})
	}
}

func TestInvalidFollowupKey(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	ref := createIssue(t, env, pid, "Review")
	before := fetchIssueViaHTTPWithComments(t, env, pid, ref)
	for _, mutation := range [][]string{{"edit", ref, "--title", "Changed"}, {"label", "add", ref, "triage"}} {
		for _, flags := range [][]string{{"--comment-idempotency-key", " ", "--comment", "Checked"}, {"--comment-idempotency-key", "key"}} {
			_, err := runCLICapture(t, env, dir, append(mutation, flags...)...)
			require.ErrorContains(t, err, "--comment-idempotency-key")
			assert.Equal(t, before, fetchIssueViaHTTPWithComments(t, env, pid, ref))
		}
	}
}
