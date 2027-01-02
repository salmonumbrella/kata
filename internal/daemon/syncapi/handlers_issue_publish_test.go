package syncapi_test

import (
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
)

func TestIssuePublishLiveClaim(t *testing.T) {
	h := newGitHubSyncHandlerHarness(t)
	create := func(title string) db.Issue {
		i, _, err := h.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: h.project.ID, Title: title, Author: "worker"})
		require.NoError(t, err)
		return i
	}
	first, second := create("First"), create("Second")
	_, err := h.store.UpsertIssueSyncBinding(t.Context(), db.UpsertIssueSyncBindingParams{
		ProjectID: h.project.ID, Provider: "github", SourceKey: "github:source", RemoteID: "source",
		DisplayName: "Example source", Config: []byte(`{}`), IntervalSeconds: 300,
	})
	require.NoError(t, err)
	check := func(t *testing.T, body map[string]any) {
		t.Helper()
		resp, raw := daemontest.PostJSON(t, h.server, issueSyncEndpoint(h.project.ID, "github", "publish"), body)
		out := daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusConflict, "issue_sync_already_running")
		require.Equal(t, "Another publish or sync may still be running. Try again later. If the result is unknown, Kata may wait up to 30 minutes.", out.Error.Message)
		require.Empty(t, out.Error.Hint)
	}
	s := h.store.(db.IssuePublicationStore)
	now := time.Now().UTC()
	claim, err := s.ClaimIssuePublication(t.Context(), db.IssuePublicationClaimParams{ProjectID: h.project.ID, IssueID: first.ID, Provider: "github", Now: now, StaleBefore: now.Add(-time.Hour)})
	require.NoError(t, err)
	_, err = s.BeginIssuePublication(t.Context(), claim.Guard, "01K00000000000000000000001")
	require.NoError(t, err)
	t.Run("another issue", func(t *testing.T) {
		check(t, map[string]any{"issue_ref": second.ShortID, "actor": "worker"})
	})
	t.Run("recovery after unknown result", func(t *testing.T) {
		check(t, map[string]any{"issue_ref": first.ShortID, "actor": "worker", "adopt": "123"})
	})
}

func TestIssuePublishRejectsInvalidRecoveryRequest(t *testing.T) {
	h := newGitHubSyncHandlerHarness(t)
	body := map[string]any{"issue_ref": "abc4", "actor": "worker", "resolve_not_created": true}
	resp, raw := daemontest.PostJSON(t, h.server, issueSyncEndpoint(h.project.ID, "github", "publish"), body)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusBadRequest, "invalid_publish_request")
}

func TestIssuePublishRestoreAdoptionExplainsDisabledSync(t *testing.T) {
	h := newGitHubSyncHandlerHarness(t)
	issue, _, err := h.store.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: h.project.ID, Title: "Native issue", Author: "worker",
	})
	require.NoError(t, err)
	_, err = h.store.UpsertIssueSyncBinding(t.Context(), db.UpsertIssueSyncBindingParams{
		ProjectID: h.project.ID, Provider: "github", SourceKey: "github:source", RemoteID: "source",
		DisplayName: "Example source", Config: []byte(`{"host":"github.com","owner":"example-owner","repo":"example-repo","repo_id":123,"title_prefix":true}`), IntervalSeconds: 300,
	})
	require.NoError(t, err)
	resp, body := daemontest.PostJSON(t, h.server, issueSyncEndpoint(h.project.ID, "github", "publish"), map[string]any{
		"issue_ref": issue.ShortID, "actor": "worker", "adopt": "issue-id:example",
	})
	require.Equal(t, http.StatusConflict, resp.StatusCode, string(body))
	require.Contains(t, string(body), "restore_adoption_requires_disabled_binding")
	require.Contains(t, string(body), "Disable sync before adopting a restored issue with --adopt.")
}

func TestIssuePublishStatusConflictAndResolution(t *testing.T) {
	h := newGitHubSyncHandlerHarness(t)
	i, _, err := h.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: h.project.ID, Title: "Private title", Body: "Private body", Author: "worker"})
	require.NoError(t, err)
	b, err := h.store.UpsertIssueSyncBinding(t.Context(), db.UpsertIssueSyncBindingParams{ProjectID: h.project.ID, Provider: "github", SourceKey: "github:source", RemoteID: "source", DisplayName: "Example source", Config: []byte(`{"host":"github.com","owner":"example-owner","repo":"example-repo","repo_id":123,"title_prefix":true}`), IntervalSeconds: 300})
	require.NoError(t, err)
	s := h.store.(db.IssuePublicationStore)
	now := time.Now().UTC()
	claim, err := s.ClaimIssuePublication(t.Context(), db.IssuePublicationClaimParams{ProjectID: h.project.ID, IssueID: i.ID, Provider: "github", Now: now, StaleBefore: now.Add(-time.Hour)})
	require.NoError(t, err)
	p, err := s.BeginIssuePublication(t.Context(), claim.Guard, "01K00000000000000000000001")
	require.NoError(t, err)
	_, err = h.store.UpsertIssueSyncBinding(t.Context(), db.UpsertIssueSyncBindingParams{ProjectID: h.project.ID, Provider: "todoist", SourceKey: "todoist:source", RemoteID: "source", DisplayName: "Other source", Config: []byte(`{}`), IntervalSeconds: 300})
	require.NoError(t, err)
	require.NoError(t, s.ReleaseIssuePublication(t.Context(), claim.Guard))
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, h.server.URL+issueSyncEndpoint(h.project.ID, "github", "status"), nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, 200, resp.StatusCode, string(raw))
	require.NotContains(t, string(raw), "Private")
	var out struct {
		Status struct {
			Pending map[string]any `json:"pending_publication"`
		}
	}
	require.NoError(t, json.Unmarshal(raw, &out))
	require.Len(t, out.Status.Pending, 4)
	require.Equal(t, p.AttemptUID, out.Status.Pending["attempt_uid"])
	otherReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, h.server.URL+issueSyncEndpoint(h.project.ID, "todoist", "status"), nil)
	require.NoError(t, err)
	otherResp, err := http.DefaultClient.Do(otherReq)
	require.NoError(t, err)
	defer func() { _ = otherResp.Body.Close() }()
	otherRaw, err := io.ReadAll(otherResp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, otherResp.StatusCode, string(otherRaw))
	out.Status.Pending = nil
	require.NoError(t, json.Unmarshal(otherRaw, &out))
	require.Equal(t, p.AttemptUID, out.Status.Pending["attempt_uid"])
	require.Equal(t, "github", out.Status.Pending["provider"])
	response, body := daemontest.PostJSON(t, h.server, issueSyncEndpoint(h.project.ID, "github", "publish"), map[string]any{"issue_ref": i.ShortID, "actor": "worker"})
	require.Equal(t, 409, response.StatusCode, string(body))
	require.Contains(t, string(body), "Inspect the provider first.")
	require.Contains(t, string(body), p.AttemptUID)
	require.NotContains(t, string(body), "Private")
	_, err = h.store.DisableIssueSyncBindingByID(t.Context(), b.ID)
	require.NoError(t, err)
	// Rerunning a resolution for an older attempt must not hand back a ready
	// command for the newer attempt, whose provider state is uninspected.
	response, body = daemontest.PostJSON(t, h.server, issueSyncEndpoint(h.project.ID, "github", "publish"), map[string]any{"issue_ref": i.ShortID, "actor": "worker", "resolve_not_created": true, "attempt": "01K00000000000000000000000", "message": "Inspected an earlier attempt"})
	require.Equal(t, http.StatusConflict, response.StatusCode, string(body))
	var mismatch struct {
		Error struct {
			Code    string         `json:"code"`
			Message string         `json:"message"`
			Data    map[string]any `json:"data"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(body, &mismatch), string(body))
	require.Equal(t, "publication_attempt_mismatch", mismatch.Error.Code, string(body))
	require.Contains(t, mismatch.Error.Message, "01K00000000000000000000000")
	require.NotContains(t, string(body), "--attempt "+p.AttemptUID, "a stale resolution must not suggest resolving the newer attempt")
	require.Equal(t, p.AttemptUID, mismatch.Error.Data["attempt_uid"])
	require.Equal(t, i.UID, mismatch.Error.Data["issue_uid"])
	claim, err = s.ClaimIssuePublication(t.Context(), db.IssuePublicationClaimParams{ProjectID: h.project.ID, IssueID: i.ID, Provider: "github", Now: time.Now().UTC(), StaleBefore: now.Add(-time.Hour), Recovery: true})
	require.NoError(t, err)
	require.NoError(t, s.RecordIssuePublicationCreated(t.Context(), claim.Guard, p.AttemptUID, db.IssuePublicationRemote{ExternalID: "issue-id:123", Status: "open", Version: now}))
	require.NoError(t, s.ReleaseIssuePublication(t.Context(), claim.Guard))
	for _, tc := range []struct {
		code string
		body map[string]any
	}{
		{"publication_source_unavailable", map[string]any{"issue_ref": i.ShortID, "actor": "worker"}},
		{"publication_attempt_mismatch", map[string]any{"issue_ref": i.ShortID, "actor": "worker", "resolve_not_created": true, "attempt": "01K00000000000000000000000", "message": "Inspected an earlier attempt"}},
	} {
		t.Run(tc.code, func(t *testing.T) {
			resp, raw := daemontest.PostJSON(t, h.server, issueSyncEndpoint(h.project.ID, "github", "publish"), tc.body)
			out := daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusConflict, "issue_publication_pending")
			require.Equal(t, tc.code+": unresolved publication (created); run kata sync github publish spoke-project#"+i.ShortID+" again", out.Error.Message)
			require.Empty(t, out.Error.Hint)
			require.Equal(t, p.AttemptUID, out.Error.Data["attempt_uid"])
			require.Equal(t, "created", out.Error.Data["phase"])
			require.NotContains(t, string(raw), "GitHub session does not support publishing")
			require.NotContains(t, string(raw), "--adopt")
			require.NotContains(t, string(raw), "--resolve-not-created")
		})
	}
	sub := h.broadcaster.Subscribe(httpd.SubFilter{ProjectID: h.project.ID})
	defer sub.Unsub()
	response, body = daemontest.PostJSON(t, h.server, issueSyncEndpoint(h.project.ID, "github", "publish"), map[string]any{"issue_ref": i.ShortID, "actor": "worker", "resolve_not_created": true, "attempt": p.AttemptUID, "message": "Inspected source and found no matching item"})
	require.Equal(t, 200, response.StatusCode, string(body))
	require.Contains(t, string(body), "resolved_not_created")
	select {
	case <-sub.Ch:
	default:
		t.Fatal("resolution audit event was not broadcast")
	}
	require.Contains(t, daemontest.EventTypesFromSink(h.hooks.Snapshot()), "issue.publication_resolved")
}

func TestIssuePublishRequiresAttributedPrincipal(t *testing.T) {
	h := newGitHubSyncHandlerHarnessWithOpts(t, gitHubSyncHarnessOpts{trustedActorHeader: "X-Example-Actor"})
	resp, body := daemontest.PostJSON(t, h.server, issueSyncEndpoint(h.project.ID, "github", "publish"), map[string]any{"issue_ref": "abc4", "actor": "forged"})
	daemontest.AssertAPIError(t, resp.StatusCode, body, http.StatusBadRequest, "actor_header_required")
}
func TestIssuePublishRejectsProjectMismatch(t *testing.T) {
	h := newGitHubSyncHandlerHarness(t)
	p, err := h.store.CreateProject(t.Context(), "other-project")
	require.NoError(t, err)
	i, _, err := h.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: p.ID, Title: "Other issue", Author: "worker"})
	require.NoError(t, err)
	resp, body := daemontest.PostJSON(t, h.server, issueSyncEndpoint(h.project.ID, "github", "publish"), map[string]any{"issue_ref": i.UID, "actor": "worker"})
	daemontest.AssertAPIError(t, resp.StatusCode, body, http.StatusNotFound, "issue_not_found")
}

func TestIssuePublishRejectsArchivedProject(t *testing.T) {
	h := newGitHubSyncHandlerHarness(t)
	i, _, err := h.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: h.project.ID, Title: "Native issue", Author: "worker"})
	require.NoError(t, err)
	_, _, err = h.store.RemoveProject(t.Context(), db.RemoveProjectParams{ProjectID: h.project.ID, Actor: "worker", Force: true})
	require.NoError(t, err)
	resp, body := daemontest.PostJSON(t, h.server, issueSyncEndpoint(h.project.ID, "github", "publish"), map[string]any{"issue_ref": i.ShortID, "actor": "worker"})
	daemontest.AssertAPIError(t, resp.StatusCode, body, http.StatusNotFound, "project_not_found")
}
