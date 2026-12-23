package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func lostReplyProxy(t *testing.T, env *testenv.Env, suffix string, save bool) (string, *atomic.Int32) {
	t.Helper()
	target, err := url.Parse(env.URL)
	require.NoError(t, err)
	proxy := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(target) }}
	var attempts atomic.Int32
	base := interceptingProxy(t, env, func(_ http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, suffix) {
			return false
		}
		attempts.Add(1)
		if save {
			proxy.ServeHTTP(httptest.NewRecorder(), r)
		}
		panic(http.ErrAbortHandler)
	})
	return base, &attempts
}

const lostReplyMessage = "selected daemon connection closed before response headers arrived; mutation result may be unknown"

func TestLostReply(t *testing.T) {
	for _, tc := range []struct{ name, path string }{
		{"create", "/issues"}, {"comment", "/comments"}, {"close", "/close"}, {"closeWithComment", "/close"}, {"followup", "/comments"},
	} {
		for _, keyed := range []bool{false, true} {
			for _, save := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/keyed=%t/save=%t", tc.name, keyed, save), func(t *testing.T) {
					checkLostReply(t, tc.name, tc.path, keyed, save)
				})
			}
		}
	}
	t.Run("changedSession", checkChangedSessionReply)
	t.Run("numericProject", checkNumericProjectReply)
	t.Run("dryRun", func(t *testing.T) {
		env, _, ref := attachmentCLIEnv(t)
		base, _ := lostReplyProxy(t, env, "/close", false)
		_, err := executeCloseAttachmentCLI(t, base, "close", ref, "--done", "-m", attachmentCloseMessage, "--test", "check", "--dry-run")
		require.Error(t, err)
		cli := cliErrorForErr(err, true)
		require.Equal(t, "daemon_unavailable", cli.Code)
		require.Empty(t, cli.Hint)
	})
	t.Run("claimComment", checkClaimCommentReply)
}

func checkChangedSessionReply(t *testing.T) {
	env, _, ref := attachmentCLIEnv(t)
	t.Setenv("KATA_CLOSE_TRANSCRIPT_ENABLED", "true")
	t.Setenv("KATA_TRANSCRIPT_AGENT", "omp")
	t.Setenv("KATA_TRANSCRIPT_SESSION_ID", transcriptSessionOne)
	base, _ := lostReplyProxy(t, env, "/close", true)
	args := []string{"close", ref, "--done", "-m", attachmentCloseMessage, "--test", "document check", "--comment", "findings", "--idempotency-key", "k"}
	_, err := executeCloseAttachmentCLI(t, base, args...)
	require.Error(t, err)
	hint := cliErrorForErr(err, true).Hint

	t.Setenv("KATA_TRANSCRIPT_SESSION_ID", transcriptSessionTwo)
	_, err = executeCloseAttachmentCLI(t, env.URL, args...)
	require.Error(t, err)
	code := cliErrorForErr(err, true).Code
	require.Equal(t, "idempotency_mismatch", code)
	_, steps, ok := strings.Cut(hint, code)
	require.True(t, ok, hint)
	require.NotContains(t, steps, "rerun the same close")
	for _, command := range []string{"show", "comment"} {
		_, rest, ok := strings.Cut(steps, "`kata "+command+" ")
		require.True(t, ok, hint)
		line, _, _ := strings.Cut(rest, "`")
		line = strings.Replace(line, "--body-stdin", "--body findings", 1)
		out, err := executeCloseAttachmentCLI(t, env.URL, strings.Fields(command+" "+line)...)
		require.NoError(t, err, out)
	}
	out, err := executeCloseAttachmentCLI(t, env.URL, "show", ref, "--json")
	require.NoError(t, err)
	var show struct {
		Issue    db.Issue
		Comments []struct{ Body string }
	}
	require.NoError(t, json.Unmarshal([]byte(out), &show))
	require.Equal(t, "closed", show.Issue.Status)
	require.Len(t, show.Comments, 1)
	require.Equal(t, "findings", show.Comments[0].Body)
}

func checkClaimCommentReply(t *testing.T) {
	env, _, ref := attachmentCLIEnv(t)
	base, _ := lostReplyProxy(t, env, "/comments", true)
	_, err := executeCloseAttachmentCLI(t, base, "claim", "spoke-project#"+ref, "--project", "hub-project", "--comment", "starting work")
	require.Error(t, err)
	cli := cliErrorForErr(err, true)
	require.Contains(t, cli.Message, "issue mutation succeeded")
	require.Contains(t, cli.Hint, "kata show "+ref+" --json --project spoke-project")
	require.Contains(t, cli.Hint, "kata comment "+ref+" --project spoke-project --body-stdin`, adding any --as or --teammate you passed originally")
}

func checkNumericProjectReply(t *testing.T) {
	env, _, _ := attachmentCLIEnv(t)
	project, err := env.DB.CreateProject(t.Context(), "9876")
	require.NoError(t, err)
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Report", Author: "operator"})
	require.NoError(t, err)
	base, _ := lostReplyProxy(t, env, "/comments", true)
	_, err = executeCloseAttachmentCLI(t, base, "edit", project.Name+"#"+issue.ShortID, "--title", "Updated report", "--comment", "starting work")
	require.Error(t, err)
	_, command, ok := strings.Cut(cliErrorForErr(err, true).Hint, "`kata show ")
	require.True(t, ok)
	args, _, _ := strings.Cut(command, "`")
	out, err := executeCloseAttachmentCLI(t, env.URL, strings.Fields("show "+args)...)
	require.NoError(t, err)
	require.Contains(t, out, issue.UID)
	require.Contains(t, out, "starting work")
}

func checkLostReply(t *testing.T, name, path string, keyed, save bool) {
	t.Helper()
	env, _, ref := attachmentCLIEnv(t)
	base, attempts := lostReplyProxy(t, env, path, save)
	before, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	const body = "private findings"
	const title = "Prepare the billing report"
	const key = "private-request-key"
	comment := []string{"comment", ref, "--body", body}
	args := []string{"close", ref, "--done", "-m", attachmentCloseMessage, "--test", "document check"}
	wantEvents := int64(1)
	switch name {
	case "create":
		args = []string{"create", title, "--body", body}
	case "comment":
		args = comment
	case "closeWithComment", "followup":
		args = append(args, "--comment", body)
		wantEvents++
	}
	if keyed {
		args = append(args, "--idempotency-key", key)
	}
	out, err := executeCloseAttachmentCLI(t, base, append(args, "--agent")...)
	require.Error(t, err, out)
	require.Equal(t, 7, exitCodeForErr(err, true), err.Error())
	cli := cliErrorForErr(err, true)
	if !keyed {
		require.EqualValues(t, 1, attempts.Load())
	}
	var agent, wire bytes.Buffer
	emitAgentError(&agent, args[0], cli)
	emitJSONError(&wire, err, true)
	for _, secret := range []string{body, title, key, attachmentCloseMessage} {
		require.NotContains(t, out+agent.String()+wire.String(), secret)
	}
	var envelope struct{ Error struct{ Code, Hint string } }
	require.NoError(t, json.Unmarshal(wire.Bytes(), &envelope))
	require.Equal(t, cli.Hint, envelope.Error.Hint)
	if name == "create" {
		require.Equal(t, "create_outcome_unknown", envelope.Error.Code)
		if !keyed {
			require.Contains(t, cli.Message, "check whether the issue was created")
		}
	} else {
		require.Equal(t, "daemon_unavailable", envelope.Error.Code)
		require.Contains(t, cli.Hint, ref)
		if path == "/comments" {
			require.Contains(t, cli.Hint, "may have been saved")
		} else {
			require.Contains(t, cli.Hint, "may have been applied")
		}
		if name == "closeWithComment" {
			require.Contains(t, cli.Hint, "The --comment was not sent.")
		}
		want := lostReplyMessage
		if name == "followup" {
			want = "issue mutation succeeded but appending --comment failed: " + want
		}
		require.Equal(t, want, cli.Message)
		if !keyed {
			require.Contains(t, cli.Hint, "kata show "+ref+" --json --project spoke-project")
			require.Contains(t, cli.Hint, "unconfirmed")
		}
	}
	if keyed {
		require.Contains(t, cli.Hint, "same --idempotency-key")
		require.Contains(t, cli.Hint, "within seven days")
		require.NotContains(t, agent.String(), "--force-new")
	}
	if cli.Hint != "" {
		require.Contains(t, agent.String(), cli.Hint)
	}
	type snapshot struct {
		Issue         db.Issue
		Comments      []struct{ Body string }
		CloseEvidence []db.Evidence `json:"close_evidence"`
	}
	readIssue := func() snapshot {
		t.Helper()
		out, err := executeCloseAttachmentCLI(t, env.URL, "show", ref, "--json")
		require.NoError(t, err)
		var show snapshot
		require.NoError(t, json.Unmarshal([]byte(out), &show))
		if show.Issue.Status == "closed" {
			require.Equal(t, new("done"), show.Issue.ClosedReason)
			require.Len(t, show.CloseEvidence, 1)
			require.Equal(t, "document check", show.CloseEvidence[0].Command)
		}
		return show
	}
	retry := true
	if !keyed {
		if name == "create" {
			cursor, err := env.DB.MaxEventID(t.Context())
			require.NoError(t, err)
			retry = cursor == before
		} else {
			show := readIssue()
			if name == "comment" || show.Issue.Status == "closed" {
				args = comment
				retry = name != "close" && len(show.Comments) == 0
			}
		}
	}
	if retry {
		out, err = executeCloseAttachmentCLI(t, env.URL, args...)
		require.NoError(t, err, out)
	}
	after, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	require.Equal(t, wantEvents, after-before)
	if name != "create" {
		show := readIssue()
		if name != "comment" {
			require.Equal(t, "closed", show.Issue.Status)
		}
		if name != "close" {
			require.Len(t, show.Comments, 1)
			require.Equal(t, body, show.Comments[0].Body)
		}
	}
}

func TestLostReplyCloseAttachment(t *testing.T) {
	env, f, ref := attachmentCLIEnv(t)
	seedCLILink(f)
	base, _ := lostReplyProxy(t, env, "/attachments/links", true)
	args := []string{"close", ref, "--done", "-m", attachmentCloseMessage, "--docbank", "42"}
	_, err := executeCloseAttachmentCLI(t, base, args...)
	require.Error(t, err)
	cli := cliErrorForErr(err, true)
	require.Equal(t, `docbank selector "42" failed; already linked attachment IDs: []; issue was not closed: `+lostReplyMessage, cli.Message)
	require.Contains(t, cli.Hint, "current version")
	require.Contains(t, cli.Hint, "unchanged")
}

func TestLostReplyShowFlags(t *testing.T) {
	resetFlags(t)
	flags.Daemon = "remote"
	flags.Project = "spoke-project"
	flags.Workspace = "/example path"
	require.Contains(t, commentRecoveryHint("abc4", flags.Project, false, false), "kata show abc4 --json --daemon remote --workspace '/example path' --project spoke-project")
	require.Contains(t, commentRecoveryHint("abc4", flags.Project, false, false), "rerun the same comment command")
	hint := closeRecoveryHint("other#abc4", false, true)
	require.Contains(t, hint, "If open, rerun the same close.")
	require.Contains(t, hint, "kata comment 'other#abc4' --daemon remote --workspace '/example path' --project spoke-project --body-stdin`, adding any --as or --teammate you passed originally")
	require.NotContains(t, hint, "audit closes")
	require.Contains(t, hint, "the close is in effect, though another caller may have made it; post only the comment")
	require.Contains(t, hint, "Else, report it as unconfirmed.")
}
