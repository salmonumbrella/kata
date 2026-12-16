package daemon_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
)

func TestClaimNextIssue(t *testing.T) {
	ctx := t.Context()
	d := openTestDB(t)
	project, err := d.db.CreateProject(ctx, "queue")
	require.NoError(t, err)
	issue, _, err := d.db.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "first", Author: "author", Labels: []string{"bug", "queue"}})
	require.NoError(t, err)
	path := fmt.Sprintf("/api/v1/projects/%d/actions/claim-next", project.ID)
	principal := daemon.Principal{Kind: daemon.PrincipalStaticToken, Actor: "worker"}
	var access daemon.HostAccessController
	post := func(key, body string) *httptest.ResponseRecorder {
		t.Helper()
		server := daemon.NewServer(daemon.ServerConfig{DB: d.db, StartedAt: d.now, HostAccess: access})
		defer func() { _ = server.Close() }()
		request := httptest.NewRequestWithContext(daemon.WithPrincipal(ctx, principal), http.MethodPost, path, strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Idempotency-Key", key)
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, request)
		return response
	}
	for _, body := range []string{`{}`, `{"ttl_seconds":59}`, `{"ttl_seconds":86401}`} {
		response := post("run", body)
		assertAPIError(t, response.Code, response.Body.Bytes(), 400, "validation")
	}
	const body = `{"ttl_seconds":60,"labels":["queue","bug"]}`
	first := post("run", body)
	require.Equal(t, 200, first.Code, first.Body.String())
	var got struct {
		Issue  *db.Issue `json:"issue"`
		Reused bool      `json:"reused"`
	}
	require.NoError(t, json.Unmarshal(first.Body.Bytes(), &got))
	require.NotNil(t, got.Issue)
	require.Equal(t, issue.UID, got.Issue.UID)
	require.False(t, got.Reused)
	expiry := got.Issue.AssignmentExpiresOn
	require.NotNil(t, expiry)
	last, err := d.db.MaxEventID(ctx)
	require.NoError(t, err)
	replay := post("run", `{"ttl_seconds":60,"labels":["BUG","queue","bug"]}`)
	require.Equal(t, 200, replay.Code, replay.Body.String())
	require.NoError(t, json.Unmarshal(replay.Body.Bytes(), &got))
	require.True(t, got.Reused)
	require.Equal(t, expiry, got.Issue.AssignmentExpiresOn)
	for _, changed := range []string{`{"ttl_seconds":61,"labels":["queue","bug"]}`, `{"ttl_seconds":60}`, `{"ttl_seconds":60,"labels":["queue","bug"],"exclude_labels":["hold"]}`} {
		res := post("run", changed)
		assertAPIError(t, res.Code, res.Body.Bytes(), 409, "idempotency_mismatch")
	}
	principal.Actor = "other"
	res := post("run", body)
	assertAPIError(t, res.Code, res.Body.Bytes(), 409, "idempotency_mismatch")
	principal = daemon.Principal{Kind: daemon.PrincipalHost, Actor: "worker", Subject: "one"}
	access = closeEvidenceHostAccess{deniedProjectID: project.ID}
	res = post("run", body)
	require.Equal(t, http.StatusNotFound, res.Code, res.Body.String())
	access = nil
	principal = daemon.Principal{Kind: daemon.PrincipalStaticToken, Actor: "worker"}
	after, err := d.db.MaxEventID(ctx)
	require.NoError(t, err)
	require.Equal(t, last, after)
	_, _, _, err = d.db.UnassignOwner(ctx, issue.ID, "worker", nil)
	require.NoError(t, err)
	res = post("run", body)
	require.Equal(t, 200, res.Code, res.Body.String())
	got.Issue = nil
	require.NoError(t, json.Unmarshal(res.Body.Bytes(), &got))
	require.NotNil(t, got.Issue)
	require.Nil(t, got.Issue.Owner)
	other, err := d.db.CreateProject(ctx, "other")
	require.NoError(t, err)
	_, err = d.db.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: project.ID, ToProjectID: other.ID, Actor: "author", IfMatchRev: got.Issue.Revision})
	require.NoError(t, err)
	res = post("run", body)
	assertAPIError(t, res.Code, res.Body.Bytes(), 404, "issue_not_found")
	another, _, err := d.db.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "second", Author: "author", Labels: []string{"queue", "bug"}})
	require.NoError(t, err)
	require.Equal(t, 200, post("second", body).Code)
	_, _, _, err = d.db.SoftDeleteIssue(ctx, another.ID, "worker", "obsolete")
	require.NoError(t, err)
	res = post("second", body)
	assertAPIError(t, res.Code, res.Body.Bytes(), 404, "issue_not_found")
	_, err = d.db.EnableProjectFederation(ctx, project.ID, "admin")
	require.NoError(t, err)
	res = post("third", body)
	assertAPIError(t, res.Code, res.Body.Bytes(), 409, "claim_next_unsupported")
}

func TestClaimNextRestrictedProjectAccess(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		f := newProjectAccessFixture(t, store)
		_, err := store.CreateLink(t.Context(), db.CreateLinkParams{FromIssueID: f.issue.ID, ToIssueID: f.visible.ID, Type: "blocks", Author: "member"})
		require.NoError(t, err)
		status, _, body := f.request(t, http.MethodPost, fmt.Sprintf("/api/v1/projects/%d/actions/claim-next", f.public.ID), "nonmember", map[string]any{"ttl_seconds": 60}, nil)
		assertAPIError(t, status, body, 409, "claim_next_unsupported")
		issue, err := store.IssueByID(t.Context(), f.visible.ID)
		require.NoError(t, err)
		require.Nil(t, issue.Owner)
	})
}

// Test the operation with an unrestricted host decision. The listener's
// restricted native project set is independently covered by the refusal test.
func TestClaimNextHostSubject(t *testing.T) {
	d := openTestDB(t)
	project, err := d.db.CreateProject(t.Context(), "host-queue")
	require.NoError(t, err)
	server := daemon.NewServer(daemon.ServerConfig{DB: d.db, StartedAt: d.now, HostAccess: assignmentHostAccess{}})
	t.Cleanup(func() { _ = server.Close() })
	post := func(subject string) *httptest.ResponseRecorder {
		ctx := daemon.WithPrincipal(t.Context(), daemon.Principal{Kind: daemon.PrincipalHost, Actor: "worker", Subject: subject})
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("/api/v1/projects/%d/actions/claim-next", project.ID), strings.NewReader(`{"ttl_seconds":60}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", "host-run")
		res := httptest.NewRecorder()
		server.API().Adapter().ServeHTTP(res, req)
		return res
	}
	first := post("one")
	require.Equal(t, 200, first.Code, first.Body.String())
	require.JSONEq(t, `{"issue":null,"reused":false}`, first.Body.String())
	second := post("two")
	assertAPIError(t, second.Code, second.Body.Bytes(), 409, "idempotency_mismatch")
}
