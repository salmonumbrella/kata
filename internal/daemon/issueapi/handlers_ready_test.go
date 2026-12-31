package issueapi_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

// readyResp is the decoded shape of a /ready response body, narrowed to the
// fields the tests assert on.
type readyResp struct {
	Issues []struct {
		KnownLease bool     `json:"known_lease"`
		ShortID    string   `json:"short_id"`
		Labels     []string `json:"labels"`
	} `json:"issues"`
}

// getReady GETs /api/v1/projects/{pid}/ready{query} and decodes the response.
// query may be empty or a leading-`?` query string (e.g. "?limit=2").
func getReady(t *testing.T, env *testenv.Env, projectID int64, query string) readyResp {
	t.Helper()
	var out readyResp
	daemontest.EnvGetJSON(t, env, daemontest.ProjectPath(projectID)+"/ready"+query, &out)
	return out
}

func TestReady_FiltersBlocked(t *testing.T) {
	env := testenv.New(t)
	pid, blocker, blocked := daemontest.SetupTwoIssues(t, env)
	standalone := daemontest.CreateIssueViaHTTP(t, env, pid, "standalone")
	daemontest.PostLink(t, env, pid, blocker, "blocks", blocked)
	blockerShort := daemontest.RefForIssue(t, env, blocker)
	blockedShort := daemontest.RefForIssue(t, env, blocked)
	standaloneShort := daemontest.RefForIssue(t, env, standalone)

	out := getReady(t, env, pid, "")
	got := map[string]bool{}
	for _, i := range out.Issues {
		got[i.ShortID] = true
	}
	assert.True(t, got[blockerShort], "blocker is ready")
	assert.True(t, got[standaloneShort], "standalone is ready")
	assert.False(t, got[blockedShort], "blocked while blocker is open")
}

func TestReady_RespectsLimit(t *testing.T) {
	env := testenv.New(t)
	pid := daemontest.InitLocalWorkspace(t, env, "kata")
	for i := range 3 {
		daemontest.CreateIssueViaHTTP(t, env, pid, fmt.Sprintf("issue %d", i))
	}

	out := getReady(t, env, pid, "?limit=2")
	assert.Len(t, out.Issues, 2)
}

func TestReady_PrioritySort(t *testing.T) {
	env := testenv.New(t)
	pid := daemontest.InitLocalWorkspace(t, env, "example-project")
	best, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: pid, Title: "priority pick", Author: "author", Priority: new(int64(1)),
	})
	require.NoError(t, err)
	daemontest.CreateIssueViaHTTP(t, env, pid, "newer unprioritized")
	for _, path := range []string{daemontest.ProjectPath(pid) + "/ready", "/api/v1/ready"} {
		t.Run(path, func(t *testing.T) {
			var out readyResp
			daemontest.EnvGetJSON(t, env, path+"?sort=priority&limit=1", &out)
			require.Len(t, out.Issues, 1)
			assert.Equal(t, best.ShortID, out.Issues[0].ShortID)
			status, _ := env.Get(t, path+"?sort=newest")
			assert.Equal(t, 400, status)
		})
	}
}

func TestReady_KnownFederatedLeaseLast(t *testing.T) {
	env := testenv.New(t)
	project, _, _ := daemontest.SetupClaimGateProject(t, env, true)
	urgent, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: project.ID, Title: "urgent leased", Author: "author", Priority: new(int64(0)),
	})
	require.NoError(t, err)
	free, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: project.ID, Title: "free", Author: "author", Priority: new(int64(4)),
	})
	require.NoError(t, err)
	daemontest.AcquireClaimGateIssue(t, env, project, urgent, "other")
	for _, path := range []string{daemontest.ProjectPath(project.ID) + "/ready", "/api/v1/ready"} {
		t.Run(path, func(t *testing.T) {
			var out readyResp
			daemontest.EnvGetJSON(t, env, path+"?sort=priority&unowned=true&limit=1", &out)
			require.Len(t, out.Issues, 1)
			assert.Equal(t, free.ShortID, out.Issues[0].ShortID)
			assert.False(t, out.Issues[0].KnownLease)

			daemontest.EnvGetJSON(t, env, path+"?sort=priority&unowned=true", &out)
			require.Len(t, out.Issues, 4)
			assert.Equal(t, urgent.ShortID, out.Issues[3].ShortID)
			assert.True(t, out.Issues[3].KnownLease)
		})
	}
}

func TestReady_UnownedAndOwnerMutuallyExclusive(t *testing.T) {
	env := testenv.New(t)
	pid := daemontest.InitLocalWorkspace(t, env, "kata")

	status, _ := env.Get(t, daemontest.ProjectPath(pid)+"/ready?unowned=true&owner=alice")
	assert.Equal(t, 400, status)
}

// TestReady_HydratesLabels pins that ready rows carry attached labels the
// way list rows do, so `kata ready` human output can render label chips.
func TestReady_HydratesLabels(t *testing.T) {
	env := testenv.New(t)
	pid := daemontest.InitLocalWorkspace(t, env, "kata")
	labeled := daemontest.CreateIssueViaHTTP(t, env, pid, "labeled")
	daemontest.CreateIssueViaHTTP(t, env, pid, "bare")
	daemontest.PostLabel(t, env, pid, labeled, "epic")
	daemontest.PostLabel(t, env, pid, labeled, "bug")
	labeledShort := daemontest.RefForIssue(t, env, labeled)

	out := getReady(t, env, pid, "")
	byShort := map[string][]string{}
	for _, i := range out.Issues {
		byShort[i.ShortID] = i.Labels
	}
	assert.ElementsMatch(t, []string{"bug", "epic"}, byShort[labeledShort],
		"ready rows carry the issue's labels")
}

// readyGlobalResp narrows the global response body to the fields these tests
// assert on.
type readyGlobalResp struct {
	Issues []struct {
		ShortID     string   `json:"short_id"`
		ProjectName string   `json:"project_name"`
		Labels      []string `json:"labels"`
	} `json:"issues"`
}

func getReadyGlobal(t *testing.T, env *testenv.Env, query string) readyGlobalResp {
	t.Helper()
	var out readyGlobalResp
	daemontest.EnvGetJSON(t, env, "/api/v1/ready"+query, &out)
	return out
}

func TestReadyGlobal_ReturnsIssuesFromAllProjects(t *testing.T) {
	env := testenv.New(t)
	pid1, _, _ := daemontest.SetupTwoIssues(t, env)
	pid2 := daemontest.InitLocalWorkspace(t, env, "other")
	daemontest.CreateIssueViaHTTP(t, env, pid2, "from second project")

	out := getReadyGlobal(t, env, "")

	projects := map[string]bool{}
	for _, i := range out.Issues {
		projects[i.ProjectName] = true
	}
	assert.GreaterOrEqual(t, len(projects), 2,
		"global ready returns issues from at least two projects, got %v", projects)
	_ = pid1
}

func TestReadyGlobal_ExcludesArchivedProjects(t *testing.T) {
	env := testenv.New(t)
	pid1, _, _ := daemontest.SetupTwoIssues(t, env)
	pid2 := daemontest.InitLocalWorkspace(t, env, "other")
	daemontest.CreateIssueViaHTTP(t, env, pid2, "doomed")

	// Look up pid2's name BEFORE archiving so we can assert no row carries it.
	p2, err := env.DB.ProjectByID(t.Context(), pid2)
	require.NoError(t, err)

	// Archive pid2 directly via the DB (bypasses the open-issues guard with
	// Force=true). This is the same pattern as the unit tests in
	// internal/db/queries_ready_test.go.
	_, _, err = env.DB.RemoveProject(t.Context(), db.RemoveProjectParams{
		ProjectID: pid2,
		Actor:     "tester",
		Force:     true,
	})
	require.NoError(t, err)

	out := getReadyGlobal(t, env, "")
	for _, i := range out.Issues {
		assert.NotEqual(t, p2.Name, i.ProjectName,
			"archived project's issues must not appear in /api/v1/ready")
	}
	_ = pid1
}

// TestReadyGlobal_HydratesLabelsAndKeepsProjectName pins that the global
// ready payload gains labels while still carrying project_name on each row
// (needed for qualified refs).
func TestReadyGlobal_HydratesLabelsAndKeepsProjectName(t *testing.T) {
	env := testenv.New(t)
	pid1 := daemontest.InitLocalWorkspace(t, env, "kata")
	pid2 := daemontest.InitLocalWorkspace(t, env, "other")
	iss1 := daemontest.CreateIssueViaHTTP(t, env, pid1, "p1 labeled")
	iss2 := daemontest.CreateIssueViaHTTP(t, env, pid2, "p2 labeled")
	daemontest.PostLabel(t, env, pid1, iss1, "epic")
	daemontest.PostLabel(t, env, pid2, iss2, "bug")
	short1 := daemontest.RefForIssue(t, env, iss1)
	short2 := daemontest.RefForIssue(t, env, iss2)

	out := getReadyGlobal(t, env, "")
	type row struct {
		project string
		labels  []string
	}
	byShort := map[string]row{}
	for _, i := range out.Issues {
		byShort[i.ShortID] = row{project: i.ProjectName, labels: i.Labels}
	}
	require.Contains(t, byShort, short1)
	require.Contains(t, byShort, short2)
	assert.NotEmpty(t, byShort[short1].project, "project_name kept on global rows")
	assert.NotEmpty(t, byShort[short2].project, "project_name kept on global rows")
	assert.Equal(t, []string{"epic"}, byShort[short1].labels,
		"labels scoped to the right project's issue")
	assert.Equal(t, []string{"bug"}, byShort[short2].labels,
		"labels scoped to the right project's issue")
}

func TestReadyGlobal_LimitCapsTotalRows(t *testing.T) {
	env := testenv.New(t)
	pid1 := daemontest.InitLocalWorkspace(t, env, "kata")
	pid2 := daemontest.InitLocalWorkspace(t, env, "other")
	for i := range 3 {
		daemontest.CreateIssueViaHTTP(t, env, pid1, fmt.Sprintf("p1 issue %d", i))
		daemontest.CreateIssueViaHTTP(t, env, pid2, fmt.Sprintf("p2 issue %d", i))
	}

	out := getReadyGlobal(t, env, "?limit=2")
	assert.Len(t, out.Issues, 2, "limit caps total rows across projects, not per-project")
}

func TestReady_DenialWithoutStatusOrAuthorityChange(t *testing.T) {
	ctx := t.Context()
	var gets atomic.Int32
	var definitive atomic.Bool
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			gets.Add(1)
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		if !definitive.Load() {
			_, _ = w.Write([]byte(`{"status":409,"error":{"code":"claim_denied","message":"pending","data":{"pending":true}}}`))
			return
		}
		_, _ = w.Write([]byte(`{"status":409,"error":{"code":"claim_denied","message":"leased"}}`))
	}))
	t.Cleanup(hub.Close)

	env := testenv.New(t)
	p, urgent := daemontest.CreateShowClaimSpokeProject(t, env)
	_, _, _, err := env.DB.UpdatePriority(ctx, urgent.ID, new(int64(0)), "tester")
	require.NoError(t, err)
	free, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: p.ID, Title: "free", Author: "tester", Priority: new(int64(1)),
	})
	require.NoError(t, err)
	daemontest.EnableClaimGateHelperSpoke(t, env.DB, p, hub.URL, 42)

	const query = "?sort=priority&unowned=true&limit=1"
	first := func(want string) {
		t.Helper()
		for _, path := range []string{
			daemontest.ProjectPath(p.ID) + "/ready", "/api/v1/ready",
		} {
			var out readyResp
			daemontest.EnvGetJSON(t, env, path+query, &out)
			require.Len(t, out.Issues, 1)
			require.Equal(t, want, out.Issues[0].ShortID)
		}
	}
	gate := func() {
		t.Helper()
		status, err := env.DB.ClaimStatusReadOnly(ctx, p.ID, urgent.UID, time.Now())
		require.NoError(t, err)
		require.False(t, status.Held)
		require.Nil(t, status.Claim)
		require.NoError(t, env.DB.CheckClaimGate(ctx, db.ClaimGateParams{
			ProjectID: p.ID, IssueRef: urgent.UID,
			Principal: daemontest.ClaimGatePrincipal(env, "other"),
			Now:       time.Now(),
		}))
	}

	claim := func() {
		t.Helper()
		resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost,
			daemontest.IssuePathRef(p.ID, urgent.ShortID, "actions/claim"),
			map[string]any{"actor": "agent", "if_unowned": true, "ttl_seconds": 300}, nil)
		daemontest.AssertAPIError(t, resp.StatusCode, raw, 409, "claim_denied")
	}
	first(urgent.ShortID)
	gate()
	claim()
	first(urgent.ShortID)
	gate()
	definitive.Store(true)
	claim()
	require.Zero(t, gets.Load())

	first(free.ShortID)
	out := getReady(t, env, p.ID, "?sort=priority&unowned=true")
	require.Len(t, out.Issues, 2)
	require.Equal(t, urgent.ShortID, out.Issues[1].ShortID)
	require.True(t, out.Issues[1].KnownLease)
	gate()

	daemontest.SetClaimBindingHubURL(t, env, p.ID, "https://replacement.example")
	first(urgent.ShortID)
	require.Zero(t, gets.Load())
}
