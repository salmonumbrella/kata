package main

import (
	"encoding/json"
	"encoding/json/jsontext"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func createNextTestIssue(t *testing.T, env *testenv.Env, projectID int64, title string, priority *int64) string {
	t.Helper()
	payload := map[string]any{"actor": "tester", "title": title}
	if priority != nil {
		payload["priority"] = *priority
	}
	type response struct {
		Issue struct {
			ShortID string `json:"short_id"`
		} `json:"issue"`
	}
	created := postJSON[response](t, env.URL+"/api/v1/projects/"+itoa(projectID)+"/issues", payload)
	return created.Issue.ShortID
}

func createFullNextTestIssue(t *testing.T, env *testenv.Env, dir, title string) string {
	t.Helper()
	ref := trimLine(runCLI(t, env, dir, "--as", "tester", "--quiet", "create", title,
		"--body", "Detailed issue context.",
		"--priority", "1",
		"--label", "bug",
		"--label", "ready",
		"--meta", "work.mode=full"))
	runCLI(t, env, dir, "--as", "tester", "comment", ref, "--body", "Detailed comment record.")
	return ref
}

func TestNext_HumanSelectsP0AndPrintsOneReadyRow(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	p0 := int64(0)
	highest := createNextTestIssue(t, env, pid, "highest priority", &p0)
	createNextTestIssue(t, env, pid, "newer unprioritized", nil)

	out := runCLI(t, env, dir, "next")

	assert.Len(t, strings.Split(out, "\n"), 1, "next prints exactly one row")
	assert.Contains(t, out, highest)
	assert.Contains(t, out, "• P0")
	assert.Contains(t, out, "highest priority")
	assert.NotContains(t, out, "newer unprioritized")
	assert.NotContains(t, out, "Ready:")
}

func TestNext_SkipsParkedMetadata(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	actionable := createIssue(t, env, pid, "actionable candidate")
	someday := createIssue(t, env, pid, "someday parked")
	future := createIssue(t, env, pid, "future parked")
	runCLI(t, env, dir, "meta", "set", "--json-value", someday, "someday", "true")
	runCLI(t, env, dir, "meta", "set", future, "scheduled_on", "2100-01-01")

	out := runCLI(t, env, dir, "next")
	assert.Contains(t, out, actionable)
	assert.NotContains(t, out, someday)
	assert.NotContains(t, out, future)
}

func TestNext_AgentOutputIsOneLine(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	p0 := int64(0)
	ref := createNextTestIssue(t, env, pid, "highest priority", &p0)

	out := runCLI(t, env, dir, "--agent", "next")

	assert.Equal(t, `OK next issue=`+ref+` priority=0 title="highest priority"`, out)
	assert.NotContains(t, out, "owner=")
}

func TestNext_JSONWrapsSelectedRawIssue(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	ref := createNextTestIssue(t, env, pid, "json candidate", nil)

	out := runCLI(t, env, dir, "--json", "next")
	var got map[string]jsontext.Value
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	require.Contains(t, got, "issue")
	assert.NotContains(t, got, "issues")
	var issue map[string]any
	require.NoError(t, json.Unmarshal(got["issue"], &issue))
	assert.Equal(t, ref, issue["short_id"])
	assert.Equal(t, "json candidate", issue["title"])
}

func TestNext_EmptyOutputs(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{name: "human", args: []string{"next"}, want: "No ready issues."},
		{name: "agent", args: []string{"--agent", "next"}, want: "OK next found=false"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env, dir, _ := setupCLIWorkspace(t)
			assert.Equal(t, tt.want, runCLI(t, env, dir, tt.args...))
		})
	}

	t.Run("json", func(t *testing.T) {
		env, dir, _ := setupCLIWorkspace(t)
		out := runCLI(t, env, dir, "--json", "next")
		var got map[string]jsontext.Value
		require.NoError(t, json.Unmarshal([]byte(out), &got))
		assert.Equal(t, "null", string(got["issue"]))
		assert.NotContains(t, got, "issues")
	})
}

func TestNext_HumanFullUsesShowDetail(t *testing.T) {
	env, dir, _ := setupCLIWorkspace(t)
	ref := createFullNextTestIssue(t, env, dir, "full detail candidate")

	out := runCLI(t, env, dir, "next", "--full")

	assert.Contains(t, out, ref+"  full detail candidate  [open]  by tester")
	assert.Contains(t, out, "Detailed issue context.")
	assert.Contains(t, out, "--- comments ---")
	assert.Contains(t, out, "Detailed comment record.")
	assert.Contains(t, out, "--- labels ---")
	assert.Contains(t, out, "bug, ready")
	assert.Contains(t, out, "--- metadata ---")
	assert.Contains(t, out, `work.mode = "full"`)
	assert.NotContains(t, out, "• P1")
}

func TestNext_AgentFullUsesNextHeaderAndShowSections(t *testing.T) {
	t.Setenv("KATA_TEAMMATE", "")
	env, dir, _ := setupCLIWorkspace(t)
	ref := createFullNextTestIssue(t, env, dir, "agent full candidate")

	out := runCLI(t, env, dir, "--agent", "next", "--full")

	assert.True(t, strings.HasPrefix(out, "OK next "+ref+"\n"), out)
	assert.Contains(t, out, "Issue: "+ref+` "agent full candidate"`)
	assert.Contains(t, out, "Status: open\n")
	assert.Contains(t, out, "Labels: bug,ready\n")
	assert.Contains(t, out, "Priority: 1\n")
	assert.Contains(t, out, "Body:\n```text\nDetailed issue context.\n```\n")
	assert.Contains(t, out, "Comments:\n")
	assert.Regexp(t, regexp.MustCompile(`(?m)^- uid=[0-9A-HJKMNP-TV-Z]{26} author=tester handle=c:[0-9a-hjkmnp-tv-z]{6,26} issue_uid=[0-9A-HJKMNP-TV-Z]{26} issue_short_id=[0-9a-z]{4,26} attributed_teammate="" creation="attribution=legacy source=tester" created_at=[^ \n]+ author_filter=tester$`), out)
	assert.Contains(t, out, "Detailed comment record.")
}

func TestNext_JSONFullUsesShowEnvelope(t *testing.T) {
	env, dir, _ := setupCLIWorkspace(t)
	ref := createFullNextTestIssue(t, env, dir, "json full candidate")

	out := runCLI(t, env, dir, "--json", "next", "--full")
	var got map[string]jsontext.Value
	require.NoError(t, json.Unmarshal([]byte(out), &got))

	for _, key := range []string{"issue", "comments", "labels", "links"} {
		assert.Contains(t, got, key)
	}
	assert.NotContains(t, got, "issues")
	var issue map[string]any
	require.NoError(t, json.Unmarshal(got["issue"], &issue))
	assert.Equal(t, ref, issue["short_id"])
	assert.Equal(t, "json full candidate", issue["title"])
}

func TestNext_FullUsesEffectiveOwnerBeforeCleanup(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	ref := createIssue(t, env, pid, "timed assignment")
	issue, err := env.DB.IssueByShortID(t.Context(), pid, ref, db.IncludeDeletedNo)
	require.NoError(t, err)
	_, err = env.DB.ClaimOwner(t.Context(), db.ClaimOwnerParams{
		IssueID: issue.ID, Actor: "worker", TTL: time.Hour, Now: time.Now().Add(-2 * time.Hour),
	})
	require.NoError(t, err)

	for name, out := range map[string]string{
		"compact": runCLI(t, env, dir, "--json", "next", "--unowned"),
		"full":    runCLI(t, env, dir, "--json", "next", "--unowned", "--full"),
		"global":  requireCmdOutput(t, env, "--json", "next", "--unowned", "--full", "--all"),
	} {
		var got struct {
			Issue map[string]any `json:"issue"`
		}
		require.NoError(t, json.Unmarshal([]byte(out), &got))
		require.Equal(t, ref, got.Issue["short_id"], "%s output %s", name, out)
		assert.Nil(t, got.Issue["owner"], name)
		assert.Nil(t, got.Issue["assignment_expires_on"], name)
	}

	agent := runCLI(t, env, dir, "--agent", "next", "--full", "--unowned")
	assert.NotContains(t, agent, "Owner: worker")
	assert.NotContains(t, agent, "Assignment-Expires-On:")
	assert.NotContains(t, runCLI(t, env, dir, "next", "--full", "--unowned"), "owner: worker")
	assert.Contains(t, runCLI(t, env, dir, "show", ref), "owner: worker until ")

	runCLIAs(t, env, dir, "replacement", "claim", ref, "--if-unowned", "--ttl", "1h")
	active := runCLI(t, env, dir, "--agent", "next", "--full")
	assert.Contains(t, active, "Owner: replacement\n")
	assert.Contains(t, active, "Assignment-Expires-On:")
}

func TestNext_FullUsesDaemonOwnershipAcrossClockSkew(t *testing.T) {
	const past = "2000-01-01T00:00:00Z"
	const future = "2100-01-01T00:00:00Z"
	for _, tc := range []struct {
		name           string
		readyOwner     string
		detailRevision int
		detailOwner    string
		expiry         string
		wantOwner      string
		changesAgain   bool
	}{
		{name: "expired on daemon", detailRevision: 2, detailOwner: "worker", expiry: future},
		{name: "active on daemon", readyOwner: "worker", detailRevision: 2, detailOwner: "worker", expiry: past, wantOwner: "worker"},
		{name: "repeated edits", detailRevision: 3, detailOwner: "worker", expiry: future, changesAgain: true},
		{name: "unrelated edit after expiry", detailRevision: 3, detailOwner: "worker", expiry: future},
		{name: "replacement after selection", detailRevision: 3, detailOwner: "replacement", expiry: past, wantOwner: "replacement"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var readyCalls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v1/health":
					_, _ = w.Write([]byte(`{"ok":true,"api_schema_version":"0.41.0"}`))
				case "/api/v1/projects/resolve":
					_, _ = w.Write([]byte(`{"project":{"id":1,"name":"example-project","uid":"01TESTPROJECTAAAAAAAAAAAAAA"}}`))
				case "/api/v1/projects/1/ready":
					revision, owner := 2, tc.readyOwner
					if n := readyCalls.Add(1); n > 2 {
						http.Error(w, "unexpected third selection", http.StatusInternalServerError)
						return
					} else if n == 2 {
						revision, owner = tc.detailRevision, tc.wantOwner
					}
					ready := map[string]any{"short_id": "abc1", "title": "candidate", "revision": revision}
					if owner != "" {
						ready["owner"] = owner
						ready["assignment_expires_on"] = tc.expiry
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"issues": []any{ready}})
				case "/api/v1/projects/1/issues/abc1":
					detail := map[string]any{
						"short_id": "abc1", "title": "candidate", "revision": tc.detailRevision,
						"owner": tc.detailOwner, "assignment_expires_on": tc.expiry,
					}
					if tc.changesAgain && readyCalls.Load() == 2 {
						detail["revision"] = tc.detailRevision + 1
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"issue": detail})
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)

			out, _, err := executeRootCapture(t, contextWithBaseURL(t.Context(), server.URL),
				"--project", "example-project", "--json", "next", "--full")
			if tc.changesAgain {
				require.ErrorContains(t, err, "retry")
				assert.Equal(t, int32(2), readyCalls.Load())
				return
			}
			require.NoError(t, err)
			var got struct {
				Issue map[string]any `json:"issue"`
			}
			require.NoError(t, json.Unmarshal([]byte(out), &got))
			require.Equal(t, "abc1", got.Issue["short_id"])
			if tc.detailRevision != 2 {
				assert.Equal(t, int32(2), readyCalls.Load())
			}
			if tc.wantOwner == "" {
				assert.Nil(t, got.Issue["owner"])
				assert.Nil(t, got.Issue["assignment_expires_on"])
			} else {
				assert.Equal(t, tc.wantOwner, got.Issue["owner"])
				assert.Equal(t, tc.expiry, got.Issue["assignment_expires_on"])
			}
		})
	}
}

func TestNext_AllFullResolvesQualifiedProject(t *testing.T) {
	env, _, pid := setupCLIWorkspace(t)
	peer := createIssue(t, env, pid, "local peer")
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	target := createNextTestIssue(t, env, project.ID, "global full candidate", new(int64(0)))
	postJSONOK(t, env.URL+"/api/v1/projects/"+itoa(project.ID)+"/issues/"+target+"/links",
		map[string]any{"actor": "tester", "type": "related", "to_ref": "kata#" + peer})

	out := requireCmdOutput(t, env, "next", "--all", "--full")

	assert.Contains(t, out, target+"  global full candidate  [open]  by tester")
	assert.Contains(t, out, "related: kata#"+peer)
}

func TestNext_EmptyFullMatchesCompactOutputs(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{name: "human", args: []string{"next"}},
		{name: "agent", args: []string{"--agent", "next"}},
		{name: "json", args: []string{"--json", "next"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env, dir, _ := setupCLIWorkspace(t)
			compact := runCLI(t, env, dir, tt.args...)
			fullArgs := append(append([]string(nil), tt.args...), "--full")
			assert.Equal(t, compact, runCLI(t, env, dir, fullArgs...))
		})
	}
}

func TestNext_OwnershipAndLabelFiltersMirrorReady(t *testing.T) {
	t.Run("ownership", func(t *testing.T) {
		env, dir, pid := setupCLIWorkspace(t)
		unowned := createIssue(t, env, pid, "unowned candidate")
		owned := createIssue(t, env, pid, "owned candidate")
		runCLI(t, env, dir, "assign", owned, "alice")

		assert.Contains(t, runCLI(t, env, dir, "next", "--unowned"), unowned)
		assert.Contains(t, runCLI(t, env, dir, "next", "--owner", "alice"), owned)
	})

	t.Run("labels", func(t *testing.T) {
		env, dir, pid := setupCLIWorkspace(t)
		plain := createIssue(t, env, pid, "plain candidate")
		bug := createIssue(t, env, pid, "bug candidate")
		runCLI(t, env, dir, "label", "add", bug, "bug")

		assert.Contains(t, runCLI(t, env, dir, "next", "--label", "bug"), bug)
		assert.Contains(t, runCLI(t, env, dir, "next", "--no-label", "bug"), plain)
	})
}

func TestNext_AllQualifiesRefAndPreservesProjectNameInJSON(t *testing.T) {
	env, _, pid := setupCLIWorkspace(t)
	ref := createIssue(t, env, pid, "global candidate")

	agentOut := requireCmdOutput(t, env, "--agent", "next", "--all")
	assert.Contains(t, agentOut, "issue=kata#"+ref)

	jsonOut := requireCmdOutput(t, env, "--json", "next", "--all")
	var got struct {
		Issue map[string]any `json:"issue"`
	}
	require.NoError(t, json.Unmarshal([]byte(jsonOut), &got))
	assert.Equal(t, "kata", got.Issue["project_name"])
}

func TestNext_AllValidationMirrorsReady(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{name: "project", args: []string{"--project", "anything", "next", "--all"}, want: "mutually exclusive"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env, dir, _ := setupCLIWorkspace(t)
			_, err := runCLICapture(t, env, dir, tt.args...)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

func TestNext_AllAcceptsFilterFlags(t *testing.T) {
	// next shares ready's option validation: the scoped filters compose with
	// --all so an agent can pick, e.g., the next unowned issue anywhere.
	env, _, pid := setupCLIWorkspace(t)
	createIssue(t, env, pid, "alpha")

	out, err := runCmdOutput(t, env, "next", "--all", "--unowned")
	require.NoError(t, err)
	assert.Contains(t, out, "alpha")
}

func TestNext_UnownedAndOwnerAreMutuallyExclusive(t *testing.T) {
	env, dir, _ := setupCLIWorkspace(t)
	_, err := runCLICapture(t, env, dir, "next", "--unowned", "--owner", "alice")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "mutually exclusive")
}

func TestNext_HasNoLimitFlag(t *testing.T) {
	env, dir, _ := setupCLIWorkspace(t)
	_, err := runCLICapture(t, env, dir, "next", "--limit", "1")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown flag: --limit")
}
