package daemon

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/agentsview"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/transcript"
)

func TestBrowserCronTranscriptReads(t *testing.T) {
	store := openAuthTestDB(t)
	project, err := store.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Example issue", Author: "operator"})
	require.NoError(t, err)
	_, closed, _, err := store.CloseIssueGuarded(t.Context(), db.CloseIssueParams{IssueID: issue.ID, Reason: "done", Actor: "operator", Message: "Completed", Transcript: &transcript.Transcript{Agent: "pi", SessionID: "example", URL: "https://agentsview.example/sessions/pi/example"}})
	require.NoError(t, err)
	service, err := agentsview.NewService(config.ResolvedAgentsView{URL: "https://agentsview.example", BrowserURL: "https://agentsview.example"}, false)
	require.NoError(t, err)
	manager := newDeterministicSessionManager(t, "http://127.0.0.1:27123", "instance_a")
	server := NewServer(ServerConfig{DB: store, UIStore: store, WebSessions: manager, AgentsView: service})
	t.Cleanup(func() { _ = server.Close() })
	handler, err := server.HandlerFor(ListenerPolicy{Kind: ListenerBrowser, Origin: "http://127.0.0.1:27123", RequireBrowserSession: true, AllowLocalSession: true})
	require.NoError(t, err)
	session, err := manager.IssueSession(Principal{Kind: PrincipalWebLocal}, "/kata")
	require.NoError(t, err)
	get := func(path string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://127.0.0.1:27123"+path, nil)
		req.AddCookie(manager.Cookie(session.Cookie))
		req.Header.Set(webSessionHeader, session.Session)
		result := httptest.NewRecorder()
		handler.ServeHTTP(result, req)
		return result
	}
	capabilities := get(fmt.Sprintf("/api/v1/projects/%d/cron/capabilities", project.ID))
	require.Equal(t, http.StatusOK, capabilities.Code, capabilities.Body.String())
	require.Contains(t, capabilities.Body.String(), `"source":"agentsview"`)
	snapshot := get("/api/v1/ui/snapshot?include_history=true&selected_issue_uid=" + issue.UID)
	require.Equal(t, http.StatusOK, snapshot.Code, snapshot.Body.String())
	var body api.UISnapshotResponseBody
	require.NoError(t, json.Unmarshal(snapshot.Body.Bytes(), &body))
	require.NotNil(t, body.Selected)
	require.NotNil(t, body.Selected.EffectiveCloseEvent)
	require.Equal(t, closed[0].UID, body.Selected.EffectiveCloseEvent.UID)
	require.NotNil(t, body.Selected.EffectiveCloseEvent.IssueUID)
	require.Equal(t, issue.UID, *body.Selected.EffectiveCloseEvent.IssueUID)
	require.Contains(t, body.Selected.EffectiveCloseEvent.Payload, "https://agentsview.example/sessions/pi/example")
	events := get(fmt.Sprintf("/api/v1/projects/%d/events?issue=%s", project.ID, issue.UID))
	require.Equal(t, http.StatusForbidden, events.Code)
}
