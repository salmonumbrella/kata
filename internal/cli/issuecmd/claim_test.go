package issuecmd

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
)

func TestClaim_HelpOmitsWorkAttention(t *testing.T) {
	help := string(clitest.ExecuteRoot(t, clitest.NewRootCmd(), "claim", "--help"))
	assert.NotContains(t, help, "work.attention")
}

func TestClaim_TTLValidation(t *testing.T) {
	clitest.SetupKataEnv(t)
	const bounds = "between 1m and 24h, such as 5m"
	for _, tc := range []struct {
		value string
		kind  string
		exit  int
		want  string
	}{
		{"5s", "validation", cli.ExitValidation, bounds},
		{"59s", "validation", cli.ExitValidation, bounds},
		{"0s", "validation", cli.ExitValidation, bounds},
		{"0", "validation", cli.ExitValidation, bounds},
		{"-1m", "validation", cli.ExitValidation, bounds},
		{"24h1s", "validation", cli.ExitValidation, bounds},
		{"61.5s", "validation", cli.ExitValidation, "whole number of seconds"},
		{"5", "usage", cli.ExitUsage, `invalid duration "5": use a duration ` + bounds},
		{"banana", "usage", cli.ExitUsage, `invalid duration "banana": use a duration ` + bounds},
	} {
		for _, mode := range []string{"--agent", "--json"} {
			t.Run(tc.value+"/"+mode, func(t *testing.T) {
				_, stderr, err := clitest.ExecuteRootCapture(t, t.Context(),
					"claim", "abcd", "--ttl", tc.value, mode)
				require.Error(t, err)
				assert.Equal(t, tc.exit, cli.ExitCodeForErr(err, cli.RunEEntered))

				message := stderr
				if mode == "--json" {
					got := clitest.ParseErrorEnvelope(t, []byte(stderr))
					assert.Equal(t, tc.kind, got.Error.Kind)
					assert.Equal(t, tc.exit, got.Error.ExitCode)
					message = got.Error.Message
				} else {
					assert.Truef(t, strings.HasPrefix(stderr, "ERR claim "+tc.kind+":"), "got %q", stderr)
				}
				assert.Contains(t, message, tc.want)
			})
		}
	}
}

func TestClaim_ForceAndIfUnownedAreMutuallyExclusive(t *testing.T) {
	_, _, err := clitest.ExecuteRootCapture(t, t.Context(),
		"claim", "abcd", "--force", "--if-unowned")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "if-unowned")
	assert.Contains(t, err.Error(), "force")
}

func TestPrintClaimMutationIncludesAssignmentExpiry(t *testing.T) {
	const response = `{"issue":{"short_id":"abcd","owner":"agent1","assignment_expires_on":"2026-09-17T21:30:00Z"},"changed":true}`

	t.Run("human", func(t *testing.T) {
		clitest.ResetFlags(t)
		var out bytes.Buffer
		cmd := &cobra.Command{}
		cmd.SetOut(&out)

		require.NoError(t, printClaimMutation(cmd, []byte(response), ""))
		assert.Equal(t, "abcd assigned to agent1 until 2026-09-17T21:30:00Z\n", out.String())
	})

	t.Run("agent", func(t *testing.T) {
		clitest.ResetFlags(t)
		cli.Flags.Mode = cli.OutputAgent
		var out bytes.Buffer
		cmd := &cobra.Command{}
		cmd.SetOut(&out)

		require.NoError(t, printClaimMutation(cmd, []byte(response), ""))
		assert.Contains(t, out.String(), "Owner: agent1\n")
		assert.Contains(t, out.String(), "Assignment-Expires-On: 2026-09-17T21:30:00Z\n")
	})
}

func TestPrintClaimMutationTimedNoOpIncludesAssignmentExpiry(t *testing.T) {
	clitest.ResetFlags(t)
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	const response = `{"issue":{"short_id":"abcd","owner":"agent1","assignment_expires_on":"2026-09-17T21:30:00Z"},"changed":false}`

	require.NoError(t, printClaimMutation(cmd, []byte(response), ""))
	assert.Equal(t, "abcd already assigned to agent1 until 2026-09-17T21:30:00Z (no-op)\n", out.String())
}

var claimPath = fakeIssuePath("abc4", "/actions/claim")

func TestClaimSendsItsOptions(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want api.ClaimRequestBody
	}{
		{nil, api.ClaimRequestBody{}},
		{[]string{"--ttl", "2m"}, api.ClaimRequestBody{TTLSeconds: new(int64(120))}},
		{[]string{"--if-unowned", "--ttl", "2h"}, api.ClaimRequestBody{IfUnowned: true, TTLSeconds: new(int64(7200))}},
		{[]string{"--force"}, api.ClaimRequestBody{Force: true}},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			d.Respond("POST "+claimPath, api.ClaimResponse{Body: api.ClaimResponseBody{Issue: fakeIssue("abc4", "plain work").Issue, Changed: true}})
			d.Output(append([]string{"--as", "worker", "claim", "abc4"}, tc.args...)...)
			var got api.ClaimRequestBody
			d.Request(http.MethodPost, claimPath).Decode(t, &got)
			tc.want.Actor = "worker"
			assert.Equal(t, tc.want, got)
		})
	}
}

const (
	testClaimSessionID     = "00000000-0000-4000-8000-000000000001"
	testClaimSessionDigest = "1c70eea224a65d97d245b39dd1247c2091ccedf28cc14b4f58ca0e5d038132cd"
)

func TestClaimSession(t *testing.T) {
	for _, tc := range []struct{ name, id, other, override, enabled, explicit, want string }{
		{"override", testClaimSessionID, "", "false", "false", "", testClaimSessionDigest},
		{"missing", "", "", "", "false", "", ""},
		{"ambiguous", testClaimSessionID, testClaimSessionID, "", "false", "", ""},
		{"invalid recording mode", testClaimSessionID, "", "", "'maybe'", "", testClaimSessionDigest},
		{"invalid recording mode with explicit session", "", "", "", "'maybe'", testClaimSessionID, testClaimSessionDigest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearTranscriptEnv(t)
			home := clitest.SetupKataEnv(t)
			if tc.explicit != "" {
				t.Setenv("KATA_TRANSCRIPT_AGENT", "claude")
				t.Setenv("KATA_TRANSCRIPT_SESSION_ID", tc.explicit)
			}
			require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("[close.transcript]\nenabled="+tc.enabled+"\n[close.transcript.session_id_env]\nclaude='EXAMPLE_SESSION'\n"), 0600))
			t.Setenv("EXAMPLE_SESSION", tc.id)
			t.Setenv("CODEX_THREAD_ID", tc.other)
			t.Setenv("KATA_CLOSE_TRANSCRIPT_ENABLED", tc.override)
			d := newBoundFakeDaemon(t)
			d.Respond("POST "+claimPath, api.ClaimResponse{Body: api.ClaimResponseBody{Issue: fakeIssue("abc4", "work").Issue, Changed: true}})
			d.Output("claim", "abc4", "--ttl", "1h")
			req := d.Request("POST", claimPath)
			assert.Equal(t, tc.want, req.Header.Get("X-Kata-Claim-Session"))
			const nextPath = "/api/v1/projects/7/ready/actions/claim"
			d.Respond("POST "+nextPath, api.ClaimNextReadyIssueResponseBody{Issue: &nextFixture, Held: true, Changed: true})
			d.Output("next", "--claim", "--ttl", "1h")
			require.Equal(t, tc.want, d.Request("POST", nextPath).Header.Get("X-Kata-Claim-Session"))
			require.NotContains(t, string(req.Body), testClaimSessionID)
			if tc.want == "" {
				_, _, err := d.Run("unassign", "abc4", "--mine")
				require.ErrorContains(t, err, "session")
				require.Len(t, d.Requests("POST", claimPath), 1)
				_, _, err = d.Run("list", "--mine")
				require.ErrorContains(t, err, "KATA_TRANSCRIPT_SESSION_ID")
				require.Empty(t, d.Requests("GET", listPath))
				return
			}

			respondList(d, completePage)
			require.Empty(t, d.Output("--as", "tester", "list", "--mine"))
			list := d.Request("GET", listPath)
			require.Equal(t, tc.want, list.Header.Get(api.ClaimSessionHeader))
			require.Equal(t, "tester", list.Query.Get("owner"))
			require.NotContains(t, list.Query.Encode(), testClaimSessionID)
			require.Empty(t, d.Requests("GET", "/api/v1/issues"))

			old := newBoundFakeDaemon(t, withAPIVersion("0.159.0"))
			_, _, err := old.Run("unassign", "abc4", "--mine")
			require.ErrorContains(t, err, "0.160.0")
			require.Empty(t, old.Requests("POST", claimPath))
			_, _, err = d.Run("unassign", "abc4", "--mine", "--expect-owner", "tester")
			require.Error(t, err)
			require.Contains(t, d.Output("--as", "tester", "unassign", "abc4", "--mine"), "unassigned")
			requests := d.Requests("POST", claimPath)
			require.Len(t, requests, 2)
			require.JSONEq(t, `{"actor":"tester","release":true}`, string(requests[1].Body))
			require.Equal(t, tc.want, requests[1].Header.Get("X-Kata-Claim-Session"))
		})
	}
}

func TestClaimOutput(t *testing.T) {
	expires := time.Date(2026, 9, 17, 21, 30, 0, 0, time.UTC)
	owned := func(i *api.IssueOut) { i.Owner = new("worker") }
	timed := func(i *api.IssueOut) { i.AssignmentExpiresOn = &expires }
	for _, tc := range []struct {
		name         string
		response     api.ClaimResponseBody
		human, agent string
	}{
		{
			"claimed", api.ClaimResponseBody{Issue: fakeIssue("abc4", "plain work", owned).Issue, Changed: true},
			"example-project#abc4 assigned to worker\n",
			"OK claim example-project#abc4\nIssue: example-project#abc4 \"plain work\"\nStatus: open\nOwner: worker\n",
		},
		{
			"timed", api.ClaimResponseBody{Issue: fakeIssue("abc4", "plain work", owned, timed).Issue, Changed: true},
			"example-project#abc4 assigned to worker until 2026-09-17T21:30:00Z\n",
			"OK claim example-project#abc4\nIssue: example-project#abc4 \"plain work\"\nStatus: open\nOwner: worker\nAssignment-Expires-On: 2026-09-17T21:30:00Z\nSession-Bound: false\n",
		},
		{
			"bound", api.ClaimResponseBody{Issue: fakeIssue("abc4", "plain work", owned, timed).Issue, Changed: true, SessionBound: true},
			"example-project#abc4 assigned to worker until 2026-09-17T21:30:00Z (session-bound)\n",
			"OK claim example-project#abc4\nIssue: example-project#abc4 \"plain work\"\nStatus: open\nOwner: worker\nAssignment-Expires-On: 2026-09-17T21:30:00Z\nSession-Bound: true\n",
		},
		{
			"already owned", api.ClaimResponseBody{Issue: fakeIssue("abc4", "plain work", owned).Issue},
			"example-project#abc4 already assigned to worker (no-op)\n",
			"OK claim example-project#abc4 changed=false\nIssue: example-project#abc4 \"plain work\"\nStatus: open\nOwner: worker\n",
		},
		{
			"taken over", api.ClaimResponseBody{Issue: fakeIssue("abc4", "plain work", owned).Issue, Changed: true, PreviousOwner: new("former-worker")},
			"example-project#abc4 assigned to worker (was: former-worker)\n",
			"OK claim example-project#abc4\nIssue: example-project#abc4 \"plain work\"\nStatus: open\nOwner: worker\nPrevious-Owner: former-worker\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			d.Respond("POST "+claimPath, api.ClaimResponse{Body: tc.response})
			assert.Equal(t, tc.human, d.Output("claim", "abc4"))
			assert.Equal(t, tc.agent, d.Output("--agent", "claim", "abc4"))
			assert.Empty(t, d.Output("--quiet", "claim", "abc4"))
		})
	}
}

// A refused claim must not leave its follow-up comment. The fake daemon fails
// the test if one is sent.
func TestClaimReportsARefusal(t *testing.T) {
	for _, tc := range []struct {
		status, exit int
		kind         cli.ErrKind
		refusal      api.ErrorEnvelope
	}{
		{http.StatusConflict, cli.ExitConflict, cli.KindConflict, fakeErrorHint("already_claimed", "issue is already assigned to other-worker", "choose another issue")},
		{http.StatusServiceUnavailable, cli.ExitDaemonUnavail, cli.KindFederationOffline, fakeErrorHint("federation_offline", "failed to push pending events for project spoke-project; the request was not sent", "retry once federation sync catches up")},
	} {
		t.Run(tc.refusal.Error.Code, func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			d.RespondStatus("POST "+claimPath, tc.status, tc.refusal)
			stdout, _, err := d.Run("claim", "abc4", "--if-unowned", "--comment", "starting")
			got := clitest.RequireCLIError(t, err, tc.exit)
			assert.Equal(t, tc.refusal.Error, api.ErrorBody{Code: got.Code, Message: got.Message, Hint: got.Hint})
			assert.Equal(t, tc.kind, got.Kind)
			assert.Empty(t, stdout)
		})
	}
}

func TestClaimPostsItsCommentAfterTheClaim(t *testing.T) {
	d := newBoundFakeDaemon(t)
	d.Respond("POST "+claimPath, api.ClaimResponse{Body: api.ClaimResponseBody{Issue: fakeIssue("abc4", "plain work").Issue, Changed: true}})
	comments := fakeIssuePath("abc4", "/comments")
	respondComment(t, d, comments, claimPath)
	d.Output("claim", "abc4", "--comment", "Working on this now")
	assert.Equal(t, []string{"Working on this now"}, commentBodies(t, d, comments))
}

// On a spoke, the daemon forwards a timed claim to the hub inside the time that
// the command allows. That must leave one full remote dial plus time to finish.
func TestClaimSendsBudgetThatOutlivesHubForward(t *testing.T) {
	t.Setenv("KATA_HTTP_TIMEOUT", "")
	d := newBoundFakeDaemon(t)
	d.Respond("POST "+claimPath, api.ClaimResponse{Body: api.ClaimResponseBody{Issue: fakeIssue("abc4", "plain work").Issue, Changed: true}})
	d.Output("claim", "abc4", "--ttl", "1h")
	budget, err := strconv.Atoi(d.Request(http.MethodPost, claimPath).Header.Get(api.RequestTimeoutHeader))
	require.NoError(t, err)
	assert.Greater(t, budget, 12_000)
	assert.LessOrEqual(t, budget, 15_000)
}

func TestClaimSessionWrites(t *testing.T) {
	meta := fakeIssuePath("abc4", "/metadata")
	for _, tc := range []struct {
		path string
		args []string
	}{
		{meta, []string{"checklist", "add", "abc4", "step"}},
		{meta, []string{"meta", "set", "abc4", "checklist", "[]", "--json-value"}},
		{meta, []string{"meta", "unset", "abc4", "checklist"}},
		{commentPath, []string{"comment", "abc4", "-m", "finding"}},
		{closePath, []string{"close", "abc4", "--wontfix", "-m", closeMessage}},
	} {
		t.Run(tc.args[0], func(t *testing.T) {
			clearTranscriptEnv(t)
			clitest.SetupKataEnv(t)
			t.Setenv("KATA_CLOSE_TRANSCRIPT_ENABLED", "false")
			guarded := append(tc.args, "--mine")
			old := newBoundFakeDaemon(t, withAPIVersion("0.161.0"))
			_, _, err := old.Run(guarded...)
			require.ErrorContains(t, err, "session")
			t.Setenv("CLAUDE_CODE_SESSION_ID", testClaimSessionID)
			_, _, err = old.Run(guarded...)
			require.ErrorContains(t, err, "0.162.0")
			require.Empty(t, old.Requests("POST", tc.path))
			d := newBoundFakeDaemon(t)
			issue := fakeIssue("abc4", "work")
			d.Respond("GET "+meta, fakeShow(issue))
			respondMetadataPatch(d, issue.Issue)
			respondComment(t, d, commentPath, "")
			d.Respond("POST "+closePath, fakeClosed(t))
			d.Output(tc.args...)
			d.Output(guarded...)
			requests := d.Requests("POST", tc.path)
			require.Len(t, requests, 2)
			require.Empty(t, requests[0].Header.Get(api.ClaimSessionHeader))
			require.NotContains(t, string(requests[0].Body), "require_claim")
			require.Equal(t, testClaimSessionDigest, requests[1].Header.Get(api.ClaimSessionHeader))
			require.Contains(t, string(requests[1].Body), `"require_claim":true`)
			require.NotContains(t, string(requests[1].Body), testClaimSessionID)
			if tc.path == closePath {
				replay := newBoundFakeDaemon(t)
				receipt := fakeRepeatClosed(t)
				receipt.Body.Reused = true
				replay.Respond("POST "+closePath, receipt)
				path := fakeIssuePath(receipt.Body.Issue.UID, "/comments")
				respondComment(t, replay, path, closePath)
				retry := append(guarded, "--comment", "note", "--idempotency-key", "retry-1")
				replay.Output(retry...)
				require.Equal(t, []string{"note"}, commentBodies(t, replay, path))

				// A replay returns the current issue, now reopened.
				reopened := newBoundFakeDaemon(t)
				receipt.Body.Issue.Status = "open"
				receipt.Body.Issue.ClosedReason = nil
				reopened.Respond("POST "+closePath, receipt)
				respondComment(t, reopened, path, closePath)
				_, _, err = reopened.Run(retry...)
				require.ErrorContains(t, err, "comment was not added")
				require.Empty(t, reopened.Requests("POST", path))
			}
		})
	}
}

func TestClaimWithChildren(t *testing.T) {
	clearTranscriptEnv(t)
	clitest.SetupKataEnv(t)
	d := newBoundFakeDaemon(t)
	_, _, err := d.Run("claim", "abc4", "--with-children")
	require.ErrorContains(t, err, "--ttl")
	args := []string{"claim", "abc4", "--with-children", "--ttl", "1h"}
	_, _, err = d.Run(args...)
	require.ErrorContains(t, err, "KATA_TRANSCRIPT_SESSION_ID")
	require.Empty(t, d.Requests("POST", claimPath))
	t.Setenv("CLAUDE_CODE_SESSION_ID", testClaimSessionID)
	old := newBoundFakeDaemon(t, withAPIVersion("0.164.0"))
	_, _, err = old.Run(args...)
	require.ErrorContains(t, err, "0.165.0")
	require.Empty(t, old.Requests("POST", claimPath))
	d.Respond("POST "+claimPath, api.ClaimResponse{Body: api.ClaimResponseBody{Issue: fakeIssue("abc4", "work").Issue, Changed: true}})
	d.Output(args...)
	req := d.Request("POST", claimPath)
	require.Contains(t, string(req.Body), `"with_children":true`)
	require.Equal(t, testClaimSessionDigest, req.Header.Get(api.ClaimSessionHeader))
	respondReady(d, nextFixture)
	d.Output("ready", "--unowned")
	d.Output("next", "--all", "--unowned")
	for _, path := range []string{"/api/v1/projects/7/ready", "/api/v1/ready"} {
		require.Equal(t, testClaimSessionDigest, d.Request("GET", path).Header.Get(api.ClaimSessionHeader))
	}
}

func TestUnassignMineProject(t *testing.T) {
	clearTranscriptEnv(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", testClaimSessionID)
	p, q := fakeIssue("abc4", "P"), fakeIssue("def7", "Q")
	releasedP, releasedQ := p.Issue, q.Issue
	for _, issue := range []*api.IssueOut{&p, &q} {
		issue.Owner = new("bot")
		issue.AssignmentExpiresOn = new(time.Now().Add(time.Hour))
	}
	first, second := fakeIssuePath(p.UID, "/actions/claim"), fakeIssuePath(q.UID, "/actions/claim")
	for _, tc := range []struct {
		name, flags    string
		offline, taken bool
		exit           int
		want           string
	}{
		{"human", "", false, false, 0, "example-project#abc4 unassigned\nexample-project#def7 unassigned\n"},
		{"quiet", "--quiet", false, false, 0, ""},
		{"agent", "--agent --quiet", false, false, 0, "OK unassign released=2\n- issue=example-project#abc4 result=released\n- issue=example-project#def7 result=released\n"},
		{"json", "--json --quiet", false, false, 0, `{"kata_api_version":1,"results":[{"ref":"example-project#abc4","uid":"` + p.UID + `","result":"released"},{"ref":"example-project#def7","uid":"` + q.UID + `","result":"released"}]}`},
		{"takeover", "--agent", false, true, 5, "- issue=example-project#abc4 result=released\n- issue=example-project#def7 result=skipped code=claim_not_held message=\"this session no longer holds it\"\n"},
		{"continue", "--agent", true, false, 7, "- issue=example-project#abc4 result=unconfirmed code=federation_offline message=offline\n- issue=example-project#def7 result=released\n"},
		{"mixed", "--quiet", true, true, 7, "example-project#abc4 unconfirmed: offline\nexample-project#def7 skipped: this session no longer holds it\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			respondList(d, completePage, p, q)
			if tc.offline {
				d.RespondStatus("POST "+first, 503, fakeErrorHint("federation_offline", "offline", "Reconnect to the hub."))
			} else {
				d.Respond("POST "+first, api.ClaimResponseBody{Issue: releasedP, Changed: true})
			}
			if tc.taken {
				d.RespondStatus("POST "+second, 409, fakeErrorHint("claim_not_held", "lost", ""))
			} else {
				d.Respond("POST "+second, api.ClaimResponseBody{Issue: releasedQ, Changed: true})
			}
			out, _, err := d.Run(append([]string{"--as", "bot", "unassign", "--mine"}, strings.Fields(tc.flags)...)...)
			if tc.exit == 0 {
				require.NoError(t, err)
			} else {
				problem := clitest.RequireCLIError(t, err, tc.exit)
				if tc.offline {
					assert.Equal(t, "Reconnect to the hub.", problem.Hint)
					assert.Equal(t, "some releases could not be confirmed", problem.Message)
				}
			}
			if tc.name == "json" {
				require.JSONEq(t, tc.want, out)
			} else {
				require.Equal(t, tc.want, out)
			}
			list := d.Request("GET", listPath)
			require.Equal(t, testClaimSessionDigest, list.Header.Get(api.ClaimSessionHeader))
			require.Equal(t, "bot", list.Query.Get("owner"))
			require.False(t, list.Query.Has("limit"))
			for _, path := range []string{first, second} {
				req := d.Request("POST", path)
				require.JSONEq(t, `{"actor":"bot","release":true}`, string(req.Body))
				require.Equal(t, testClaimSessionDigest, req.Header.Get(api.ClaimSessionHeader))
			}
		})
	}

	d := newBoundFakeDaemon(t)
	respondList(d, completePage)
	require.Equal(t, "no session-bound claims found in example-project\n", d.Output("unassign", "--mine"))
	require.Empty(t, d.Output("unassign", "--mine", "--quiet"))
	require.JSONEq(t, `{"kata_api_version":1,"results":[]}`, d.Output("unassign", "--mine", "--json"))
	failed := newBoundFakeDaemon(t)
	failed.RespondStatus("GET "+listPath, 503, fakeErrorHint("federation_offline", "list failed", ""))
	_, _, err := failed.Run("unassign", "--mine")
	require.ErrorContains(t, err, "list failed")
}

func TestUnassignMineProjectPreflight(t *testing.T) {
	clearTranscriptEnv(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", testClaimSessionID)
	for _, tc := range []struct {
		name, args string
		exit       int
		message    string
	}{
		{"bare", "", 2, "unassign needs an issue ref, or --mine"},
		{"owner", "--expect-owner bot", 2, "unassign needs an issue ref"},
		{"comment", "--mine --comment note", 3, "--comment needs an issue ref"},
		{"old", "--mine", 3, "0.161.0"},
		{"missing", "--mine", 3, "session"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			version := "0.161.0"
			switch tc.name {
			case "old":
				version = "0.160.0"
			case "missing":
				t.Setenv("CLAUDE_CODE_SESSION_ID", "")
			}
			d := newBoundFakeDaemon(t, withAPIVersion(version))
			_, _, err := d.Run(append([]string{"unassign"}, strings.Fields(tc.args)...)...)
			require.ErrorContains(t, err, tc.message)
			_ = clitest.RequireCLIError(t, err, tc.exit)
			require.Empty(t, d.Requests("GET", listPath))
		})
	}
}
