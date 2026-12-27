package issueapi_test

import (
	"encoding/json/v2"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
	katauid "go.kenn.io/kata/internal/uid"
)

func TestClaimReleaseValidation(t *testing.T) {
	env := testenv.New(t)
	pid := daemontest.MakeProject(t, env, "", "example-project")
	issue := daemontest.MakeIssue(t, env, pid, "work")
	path := daemontest.IssuePathRef(pid, issue.ShortID, "actions/claim")
	for _, tc := range []struct {
		session, field string
		value          any
	}{
		{"", "", nil},
		{"invalid", "", nil},
		{strings.Repeat("a", 64), "force", true},
		{strings.Repeat("a", 64), "if_unowned", true},
		{strings.Repeat("a", 64), "ttl_seconds", 60},
	} {
		body := map[string]any{"actor": "bot", "release": true}
		if tc.field != "" {
			body[tc.field] = tc.value
		}
		resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, path, body, map[string]string{"X-Kata-Claim-Session": tc.session})
		require.Equal(t, 400, resp.StatusCode, string(raw))
	}
}

func TestClaimNextReadyValidation(t *testing.T) {
	env := testenv.New(t)
	pid := daemontest.MakeProject(t, env, "", "example-project")
	issue := daemontest.MakeIssue(t, env, pid, "ready")
	for _, body := range []map[string]any{
		{"actor": "alice", "ttl_seconds": 300, "under": nil},
		{"actor": "alice", "ttl_seconds": 300, "under": ""},
		{"actor": "alice", "ttl_seconds": 300, "labels": []string{"Queue"}},
		{"actor": "alice", "ttl_seconds": 300, "exclude_labels": []string{" paused"}},
		{"actor": "  ", "ttl_seconds": 300}, {"actor": "alice", "ttl_seconds": 59}, {"actor": "alice", "ttl_seconds": 86401},
	} {
		resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ProjectPath(pid)+"/ready/actions/claim", body, nil)
		require.Equal(t, 400, resp.StatusCode, string(raw))
	}
	stored, err := env.DB.IssueByID(t.Context(), issue.ID)
	require.NoError(t, err)
	require.Nil(t, stored.Owner)
}

func TestClaimNextReadyReplay(t *testing.T) {
	env := testenv.New(t)
	pid := daemontest.MakeProject(t, env, "", "example-project")
	path := daemontest.ProjectPath(pid) + "/ready/actions/claim"
	headers := map[string]string{"Idempotency-Key": "run"}
	body := map[string]any{"actor": "alice", "ttl_seconds": 300, "labels": []string{"api", "queue"}, "exclude_labels": []string{"paused", "later"}}
	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, path, body, headers)
	require.Equal(t, 200, resp.StatusCode, string(raw))
	require.JSONEq(t, `{"session_bound":false,"issue":null,"changed":false,"held":false}`, string(raw))

	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: pid, Title: "ready", Author: "tester", Labels: []string{"api", "queue"}})
	require.NoError(t, err)
	parent := daemontest.MakeIssue(t, env, pid, "outside filter")
	excluded, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: pid, Title: "excluded", Author: "tester", Labels: []string{"api", "queue", "paused"}, Priority: new(int64(0)),
	})
	require.NoError(t, err)
	for _, id := range []int64{issue.ID, excluded.ID} {
		_, err = env.DB.CreateLink(t.Context(), db.CreateLinkParams{FromIssueID: id, ToIssueID: parent.ID, Type: "parent", Author: "tester"})
		require.NoError(t, err)
	}
	body["under"] = parent.ShortID

	claim := func() api.ClaimNextReadyIssueResponseBody {
		t.Helper()
		resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, path, body, headers)
		require.Equal(t, 200, resp.StatusCode, string(raw))
		var out api.ClaimNextReadyIssueResponseBody
		require.NoError(t, json.Unmarshal(raw, &out))
		require.NotNil(t, out.Issue)
		require.Equal(t, issue.UID, out.Issue.UID)
		return out
	}
	headers["X-Kata-Claim-Session"] = strings.Repeat("a", 64)
	first := claim()
	require.True(t, first.Changed)
	require.True(t, first.Held)
	require.True(t, first.SessionBound)
	require.NotEmpty(t, first.Issue.QualifiedID)
	require.ElementsMatch(t, []string{"api", "queue"}, first.Issue.Labels)
	require.NotNil(t, first.Issue.Owner)
	require.Equal(t, "alice", *first.Issue.Owner)
	require.NotNil(t, first.Issue.AssignmentExpiresOn)
	body["labels"] = []string{"queue", "api", "api"}
	body["exclude_labels"] = []string{"later", "paused", "later"}
	body["under"] = parent.UID
	retry := claim()
	require.False(t, retry.Changed)
	require.Equal(t, first.Issue.AssignmentExpiresOn, retry.Issue.AssignmentExpiresOn)
	require.True(t, retry.Held)
	other, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: pid, Title: "other", Author: "tester", Labels: []string{"api", "queue"}})
	require.NoError(t, err)
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.IssuePathRef(pid, issue.ShortID, "actions/claim"), map[string]any{"actor": "alice", "force": true, "ttl_seconds": 3600}, map[string]string{"X-Kata-Claim-Session": strings.Repeat("b", 64)})
	require.Equal(t, 200, resp.StatusCode, string(raw))
	require.False(t, claim().Held)
	other, err = env.DB.IssueByID(t.Context(), other.ID)
	require.NoError(t, err)
	require.Nil(t, other.Owner)
	_, _, _, err = env.DB.UpdateOwner(t.Context(), issue.ID, nil, "alice")
	require.NoError(t, err)
	require.False(t, claim().Held)
	_, _, _, err = env.DB.UpdateOwner(t.Context(), issue.ID, new("alice"), "alice")
	require.NoError(t, err)
	require.True(t, claim().Held)
	for field, value := range map[string]any{"under": other.UID, "actor": "bob", "ttl_seconds": 301, "labels": []string{}, "exclude_labels": []string{"paused"}} {
		old := body[field]
		body[field] = value
		resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, path, body, headers)
		daemontest.AssertAPIError(t, resp.StatusCode, raw, 409, "idempotency_mismatch")
		body[field] = old
	}
	delete(body, "under")
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, path, body, headers)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, 409, "idempotency_mismatch")
	body["under"] = parent.UID
	_, _, _, err = env.DB.SoftDeleteIssue(t.Context(), issue.ID, "alice", "duplicate")
	require.NoError(t, err)
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, path, body, headers)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, 409, "idempotency_unavailable")
}

func TestClaimNextReadyScoped(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	root := daemontest.MakeIssue(t, env, project.ID, "visible")
	hidden := daemontest.MakeIssue(t, env, project.ID, "outside subtree")
	daemontest.NewScopedTokens(t, env, project, root)
	headers := map[string]string{"Authorization": "Bearer worker-token"}
	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodGet, daemontest.ProjectPath(project.ID)+"/ready?under="+hidden.UID, nil, headers)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, 404, "issue_not_found")

	path := daemontest.ProjectPath(project.ID) + "/ready/actions/claim"
	headers["Idempotency-Key"] = "run"
	body := map[string]any{"actor": "spoof", "ttl_seconds": 300}
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, path, body, headers)
	require.Equal(t, 200, resp.StatusCode, string(raw))
	var out api.ClaimNextReadyIssueResponseBody
	require.NoError(t, json.Unmarshal(raw, &out))
	require.NotNil(t, out.Issue)
	require.Equal(t, root.UID, out.Issue.UID)
	require.NotNil(t, out.Issue.Owner)
	require.Equal(t, "worker-a", *out.Issue.Owner)
	headers["Authorization"] = "Bearer coordinator-token"
	headers["Idempotency-Key"] = "another"
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, path, body, headers)
	require.Equal(t, 200, resp.StatusCode, string(raw))
	require.Contains(t, string(raw), hidden.UID)
	headers["Authorization"] = "Bearer worker-token"
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, path, body, headers)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, 409, "idempotency_unavailable")
	require.NotContains(t, string(raw), hidden.UID)
}

func TestClaimNextReadyEnrollmentRequiresAllGrants(t *testing.T) {
	for _, caps := range []string{"claim,pull", "claim,push", "pull,push"} {
		t.Run(caps, func(t *testing.T) {
			hub := testenv.New(t)
			hp, issue := daemontest.CreateClaimHubIssue(t, hub)
			spokeUID, err := katauid.New()
			require.NoError(t, err)
			token := daemontest.CreateClaimEnrollment(t, hub, hp.ID, spokeUID, caps).Token
			resp, raw := daemontest.EnvDoRaw(t, hub, http.MethodPost, daemontest.ProjectPath(hp.ID)+"/ready/actions/claim", map[string]any{"actor": "tester", "ttl_seconds": 300}, map[string]string{"Authorization": "Bearer " + token})
			daemontest.AssertAPIError(t, resp.StatusCode, raw, 403, "auth_invalid")
			current, err := hub.DB.IssueByID(t.Context(), issue.ID)
			require.NoError(t, err)
			require.Nil(t, current.Owner)
		})
	}
}
