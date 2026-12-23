package main

import (
	"encoding/json"
	"encoding/json/jsontext"
	"regexp"
	"strings"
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
	assert.Equal(t, runCLI(t, env, dir, "--json", "show", ref), out)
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

func TestNext_AllFullResolvesQualifiedProject(t *testing.T) {
	env, _, pid := setupCLIWorkspace(t)
	peer := createIssue(t, env, pid, "local peer")
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	target := createNextTestIssue(t, env, project.ID, "global full candidate", new(int64(0)))
	postJSONOK(t, env.URL+"/api/v1/projects/"+itoa(project.ID)+"/issues/"+target+"/links",
		map[string]any{"actor": "tester", "type": "related", "to_ref": "kata#" + peer})

	out := requireCmdOutput(t, env, "next", "--all", "--full")

	qualified := project.Name + "#" + target
	assert.Contains(t, out, qualified+"  global full candidate  [open]  by tester")
	assert.Contains(t, out, "related: kata#"+peer)

	agent := requireCmdOutput(t, env, "next", "--all", "--full", "--agent")
	assert.Contains(t, agent, "OK next "+qualified+"\n")
	assert.Contains(t, agent, "Issue: "+qualified+` "global full candidate"`)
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
	require.Contains(t, runCLI(t, env, dir, "show", ref), "owner: worker until ")

	for _, out := range []string{
		runCLI(t, env, dir, "next", "--unowned", "--full", "--json"),
		requireCmdOutput(t, env, "next", "--all", "--unowned", "--full", "--json"),
	} {
		var got struct {
			Issue map[string]any `json:"issue"`
		}
		require.NoError(t, json.Unmarshal([]byte(out), &got))
		assert.Equal(t, ref, got.Issue["short_id"])
		assert.NotContains(t, got.Issue, "owner")
		assert.NotContains(t, got.Issue, "assignment_expires_on")
	}
	agent := runCLI(t, env, dir, "next", "--full", "--unowned", "--agent")
	assert.NotContains(t, agent, "Owner:")
	assert.NotContains(t, agent, "Assignment-Expires-On:")
	assert.NotContains(t, runCLI(t, env, dir, "next", "--full"), "owner: worker")

	// Keep the ready selection while an unrelated edit advances the revision.
	var selected struct {
		Issue readyIssueForCLI `json:"issue"`
	}
	require.NoError(t, json.Unmarshal([]byte(runCLI(t, env, dir, "next", "--unowned", "--json")), &selected))
	runCLI(t, env, dir, "meta", "set", ref, "work.mode", "full")
	resetFlags(t)
	cmd := newRootCmd()
	flags.Workspace = dir
	cmd.SetContext(contextWithBaseURL(t.Context(), env.URL))
	var out strings.Builder
	cmd.SetOut(&out)
	require.NoError(t, runShow(cmd, ref, "next", showRunOptions{Next: &selected.Issue}))
	assert.NotContains(t, out.String(), "owner: worker")

	runCLIAs(t, env, dir, "replacement", "claim", ref, "--if-unowned", "--ttl", "1h")

	// A timed claim made after selection is still active.
	out.Reset()
	require.NoError(t, runShow(cmd, ref, "next", showRunOptions{Next: &selected.Issue}))
	assert.Contains(t, out.String(), "owner: replacement")

	active := runCLI(t, env, dir, "next", "--full", "--agent")
	assert.Contains(t, active, "Owner: replacement\n")
	assert.Contains(t, active, "Assignment-Expires-On:")

	// A permanent assignment made after selection cannot have expired.
	runCLI(t, env, dir, "assign", ref, "alice")
	out.Reset()
	require.NoError(t, runShow(cmd, ref, "next", showRunOptions{Next: &selected.Issue}))
	assert.Contains(t, out.String(), "owner: alice")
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
