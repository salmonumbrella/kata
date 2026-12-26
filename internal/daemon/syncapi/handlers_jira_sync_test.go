package syncapi_test

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
)

func TestJiraSyncEnableAndImport(t *testing.T) {
	t.Setenv("KATA_JIRA_TOKEN", "dummy-token")
	t.Setenv("KATA_JIRA_USER", "dummy@example.invalid")
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, token, ok := r.BasicAuth()
		require.True(t, ok)
		require.Equal(t, "dummy@example.invalid", user)
		require.Equal(t, "dummy-token", token)
		switch r.URL.Path {
		case "/rest/api/2/project/EXAMPLE", "/rest/api/2/project/10000":
			_, _ = w.Write([]byte(`{"id":"10000","key":"EXAMPLE","name":"Example"}`))
		case "/rest/api/2/project/10000/statuses":
			_, _ = w.Write([]byte(`[{"id":"10","name":"Task","statuses":[{"id":"1","name":"Ready","statusCategory":{"key":"new"}},{"id":"2","name":"Done","statusCategory":{"key":"done"}}]}]`))
		case "/rest/api/2/serverInfo":
			_, _ = w.Write([]byte(`{"baseUrl":"https://jira.example","deploymentType":"Cloud","serverTime":"2026-01-01T00:00:00.000+0000"}`))
		case "/rest/api/2/issue/10100":
			_, _ = w.Write([]byte(`{"id":"10100","key":"EXAMPLE-1","fields":{"project":{"id":"10000"},"updated":"2026-01-01T00:00:00Z","status":{"id":"1","statusCategory":{"key":"new"}}}}`))
		case "/rest/api/2/search/jql":
			_, _ = w.Write([]byte(`{"issues":[{"id":"10100","key":"EXAMPLE-1","fields":{"project":{"id":"10000"},"summary":"Example issue","description":"Example body","created":"2026-01-01T00:00:00.000+0000","updated":"2026-01-01T00:00:00.000+0000","status":{"id":"1","statusCategory":{"key":"new"}}}}],"isLast":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer remote.Close()
	d := daemontest.OpenTestDB(t)
	p, err := d.Db.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	_, err = d.Db.UpsertIssueSyncBinding(t.Context(), db.UpsertIssueSyncBindingParams{ProjectID: p.ID, Provider: "github", SourceKey: "github:R_example", RemoteID: "R_example", DisplayName: "Example", IntervalSeconds: 300, Config: []byte("{}")})
	require.NoError(t, err)
	var wakes atomic.Int32
	server := daemontest.StartTestServer(t, httpd.Config{DB: d.Db, JiraSyncWake: func() { wakes.Add(1) }, JiraSyncConfig: config.JiraSyncConfig{BaseURL: remote.URL}})
	resp, raw := daemontest.PostJSON(t, server, issueSyncEndpoint(p.ID, "jira", "enable"), map[string]any{"status_sync": "two-way", "config": map[string]any{"project": "EXAMPLE", "closed_status": "Done", "open_status": "1", "resolution": "Fixed", "title_prefix": false}})
	require.Equal(t, 200, resp.StatusCode, string(raw))
	resp, raw = daemontest.PostJSON(t, server, issueSyncEndpoint(p.ID, "jira", "once"), map[string]any{})
	require.Equal(t, 200, resp.StatusCode, string(raw))
	require.Contains(t, string(raw), `"created":1`)
	require.Equal(t, int32(2), wakes.Load())
	resp, raw = daemontest.PostJSON(t, server, issueSyncEndpoint(p.ID, "jira", "enable"), map[string]any{})
	require.Equal(t, 200, resp.StatusCode, string(raw))
	resp, raw = daemontest.PostJSON(t, server, issueSyncEndpoint(p.ID, "jira", "once"), map[string]any{})
	require.Equal(t, 200, resp.StatusCode, string(raw))
	require.Contains(t, string(raw), `"status_sync":"two-way"`)
	require.Contains(t, string(raw), "\"closed_status_id\":\"2\"")
	require.Contains(t, string(raw), `"resolution":"Fixed"`)
	require.Contains(t, string(raw), "\"issue_type_id\":\"10\"")
	resp, raw = daemontest.PostJSON(t, server, issueSyncEndpoint(p.ID, "jira", "enable"), map[string]any{"config": map[string]any{"closed_status": "Ready"}})
	require.Equal(t, 400, resp.StatusCode, string(raw))
	resp, raw = daemontest.PostJSON(t, server, issueSyncEndpoint(p.ID, "jira", "enable"), map[string]any{"config": map[string]any{"closed_status": "", "open_status": "", "resolution": ""}})
	require.Equal(t, 200, resp.StatusCode, string(raw))
	saved, err := d.Db.IssueSyncBindingByProjectProvider(t.Context(), p.ID, "jira")
	require.NoError(t, err)
	require.NotContains(t, string(saved.Config), "closed_status_id")
	require.NotContains(t, string(saved.Config), "open_status_id")
	require.NotContains(t, string(saved.Config), "resolution")
}

func TestJiraEnableLookupErrors(t *testing.T) {
	for _, tc := range []struct {
		name, selector, token, code string
		upstream, want              int
		retry                       bool
	}{
		{"selector", "invalid selector", "dummy-token", "validation", 200, 400, false},
		{"credentials", "EXAMPLE", "", "jira_credentials_unavailable", 200, 503, false},
		{"unauthorized", "EXAMPLE", "dummy-token", "jira_auth", 401, 502, false},
		{"forbidden", "EXAMPLE", "dummy-token", "jira_auth", 403, 502, false},
		{"missing project", "EXAMPLE", "dummy-token", "validation", 404, 400, false},
		{"rate limit", "EXAMPLE", "dummy-token", "jira_rate_limited", 429, 429, true},
		{"statuses", "EXAMPLE", "dummy-token", "jira_unavailable", 200, 502, false},
		{"unavailable", "EXAMPLE", "dummy-token", "jira_unavailable", 503, 502, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("KATA_JIRA_TOKEN", tc.token)
			t.Setenv("KATA_JIRA_USER", "dummy@example.invalid")
			remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.name == "statuses" && r.URL.Path == "/rest/api/2/project/EXAMPLE" {
					_, _ = w.Write([]byte(`{"id":"10000","key":"EXAMPLE"}`))
					return
				}
				w.Header().Set("Retry-After", "23")
				http.Error(w, "private synthetic response body", tc.upstream)
			}))
			defer remote.Close()
			d := daemontest.OpenTestDB(t)
			p, err := d.Db.CreateProject(t.Context(), "example-project")
			require.NoError(t, err)
			server := daemontest.StartTestServer(t, httpd.Config{DB: d.Db, JiraSyncConfig: config.JiraSyncConfig{BaseURL: remote.URL}})
			resp, raw := daemontest.PostJSON(t, server, issueSyncEndpoint(p.ID, "jira", "enable"), map[string]any{"config": map[string]any{"project": tc.selector}})
			require.Equal(t, tc.want, resp.StatusCode, string(raw))
			require.Contains(t, string(raw), tc.code)
			require.NotContains(t, string(raw), "private synthetic response body")
			require.NotContains(t, string(raw), "dummy-token")
			if tc.retry {
				require.Contains(t, string(raw), `"retry_after_seconds":23`)
			}
			_, err = d.Db.IssueSyncBindingByProjectProvider(t.Context(), p.ID, "jira")
			require.ErrorIs(t, err, db.ErrNotFound)
		})
	}
}
