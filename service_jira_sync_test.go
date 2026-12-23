package kata

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestServiceJiraScheduledSync(t *testing.T) {
	t.Setenv("KATA_JIRA_USER", "dummy@example.invalid")
	t.Setenv("KATA_JIRA_TOKEN", "dummy-token")
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rest/api/2/project/EXAMPLE", "/rest/api/2/project/10000":
			_, _ = w.Write([]byte(`{"id":"10000","key":"EXAMPLE","name":"Example"}`))
		case "/rest/api/2/project/10000/statuses":
			_, _ = w.Write([]byte(`[{"id":"10","name":"Task","statuses":[{"id":"1","name":"Ready","statusCategory":{"key":"new"}},{"id":"2","name":"Done","statusCategory":{"key":"done"}}]}]`))
		case "/rest/api/2/serverInfo":
			_, _ = w.Write([]byte(`{"baseUrl":"https://jira.example","deploymentType":"Cloud"}`))
		case "/rest/api/2/search/jql":
			_, _ = w.Write([]byte(`{"issues":[{"id":"10100","key":"EXAMPLE-1","fields":{"project":{"id":"10000"},"summary":"Scheduled issue","created":"2026-01-01T00:00:00.000+0000","updated":"2026-01-01T00:00:00.000+0000","status":{"id":"11","statusCategory":{"key":"new"}}}}],"isLast":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer remote.Close()
	s, err := New(t.Context(), Config{DSN: filepath.Join(t.TempDir(), "service.db"), Auth: AuthConfig{TrustCallerAuthentication: true}, JiraSync: JiraSyncConfig{BaseURL: remote.URL}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	p, err := s.store.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, fmt.Sprintf("/api/v1/projects/%d/issue-sync/jira/enable", p.ID), strings.NewReader(`{"config":{"project":"EXAMPLE"}}`))
	request.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, request)
	require.Equal(t, 200, w.Code, w.Body.String())
	record := &runtimeNotionRecordingStore{Storage: s.store, recorded: make(chan db.IssueSyncStatus, 1)}
	s.store = record
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	defer func() { cancel(); require.NoError(t, <-done) }()
	status := waitRuntimeNotionRecord(t, record.recorded)
	require.NotNil(t, status.LastSuccessAt)
	require.Equal(t, 1, status.LastCreated)
}
