package daemon_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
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
	const body = `{"ttl_seconds":60,"labels":["queue","bug"]}`
	tooMany := strings.Repeat(`"queue",`, 32) + `"queue"`
	for name, invalid := range map[string]string{
		"missing TTL":         `{}`,
		"short TTL":           `{"ttl_seconds":59}`,
		"long TTL":            `{"ttl_seconds":86401}`,
		"bad label":           `{"ttl_seconds":60,"labels":["hold "]}`,
		"bad exclusion":       `{"ttl_seconds":60,"exclude_labels":["hold "]}`,
		"too many labels":     `{"ttl_seconds":60,"labels":[` + tooMany + `]}`,
		"too many exclusions": `{"ttl_seconds":60,"exclude_labels":[` + tooMany + `]}`,
	} {
		t.Run(name, func(t *testing.T) {
			response := post("run", invalid)
			assertAPIError(t, response.Code, response.Body.Bytes(), 400, "validation")
		})
	}
	t.Run("empty key", func(t *testing.T) {
		response := post("", body)
		assertAPIError(t, response.Code, response.Body.Bytes(), 400, "validation")
	})
	// Invalid requests must leave both the key and the issue available.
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
	require.NotNil(t, got.Issue.AssignmentExpiresOn)
	expiry := *got.Issue.AssignmentExpiresOn
	last, err := d.db.MaxEventID(ctx)
	require.NoError(t, err)
	replay := post("run", `{"ttl_seconds":60,"labels":["BUG","queue","bug"]}`)
	require.Equal(t, 200, replay.Code, replay.Body.String())
	got.Issue = nil
	require.NoError(t, json.Unmarshal(replay.Body.Bytes(), &got))
	require.True(t, got.Reused)
	require.NotNil(t, got.Issue)
	require.NotNil(t, got.Issue.AssignmentExpiresOn)
	require.Equal(t, expiry, *got.Issue.AssignmentExpiresOn)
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
	access = assignmentHostAccess{}
	res = post("host-run", body)
	require.Equal(t, http.StatusOK, res.Code, res.Body.String())
	require.JSONEq(t, `{"issue":null,"reused":false}`, res.Body.String())
	principal.Subject = "two"
	res = post("host-run", body)
	assertAPIError(t, res.Code, res.Body.Bytes(), 409, "idempotency_mismatch")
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
}

func TestClaimNextUnsupported(t *testing.T) {
	check := func(t *testing.T, env *testenv.Env, project db.Project) {
		t.Helper()
		res, body := envDoRaw(t, env, http.MethodPost, fmt.Sprintf("/api/v1/projects/%d/actions/claim-next", project.ID),
			map[string]any{"ttl_seconds": 60, "actor": "worker"}, nil)
		assertAPIError(t, res.StatusCode, body, http.StatusConflict, "claim_next_unsupported")
	}
	t.Run("hub", func(t *testing.T) {
		env := testenv.New(t)
		check(t, env, createFederatedHubProject(t, env, "hub-project"))
	})
	t.Run("paused spoke", func(t *testing.T) {
		env := testenv.New(t)
		project, binding := newSpokeProjectWithOpenIssue(t, env)
		binding.Enabled = false
		_, err := env.DB.UpsertFederationBinding(t.Context(), binding)
		require.NoError(t, err)
		check(t, env, project)
	})
	t.Run("hidden project", checkClaimNextRestrictedProjectAccess)
}

func checkClaimNextRestrictedProjectAccess(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		f := newProjectAccessFixture(t, store)
		_, err := store.CreateLink(t.Context(), db.CreateLinkParams{FromIssueID: f.issue.ID, ToIssueID: f.visible.ID, Type: "blocks", Author: "member"})
		require.NoError(t, err)
		post := func(project db.Project, actor string) (int, []byte) {
			status, _, body := f.request(t, http.MethodPost, fmt.Sprintf("/api/v1/projects/%d/actions/claim-next", project.ID), actor, map[string]any{"ttl_seconds": 60}, map[string]string{"Idempotency-Key": "run"})
			return status, body
		}
		status, body := post(f.private, "nonmember")
		assertAPIError(t, status, body, 404, "not_found")
		status, body = post(db.Project{ID: f.public.ID + 1}, "nonmember")
		assertAPIError(t, status, body, 404, "not_found")
		status, body = post(f.public, "nonmember")
		assertAPIError(t, status, body, 409, "claim_next_unsupported")
		status, body = post(f.public, "member")
		require.Equal(t, http.StatusOK, status, string(body))
		require.JSONEq(t, `{"issue":null,"reused":false}`, string(body))
		issue, err := store.IssueByID(t.Context(), f.visible.ID)
		require.NoError(t, err)
		require.Nil(t, issue.Owner)
		status, body = post(f.private, "member")
		require.Equal(t, http.StatusOK, status, string(body))
		claimed, err := store.IssueByID(t.Context(), f.issue.ID)
		require.NoError(t, err)
		require.NotNil(t, claimed.Owner)
		require.Equal(t, "member", *claimed.Owner)
		projectAccessHiddenProject(t, store, "another-private-project")
		status, body = post(f.public, "member")
		require.Equal(t, http.StatusOK, status, string(body))
		require.JSONEq(t, `{"issue":null,"reused":true}`, string(body))
	})
}

type revokeBeforeClaimNextStore struct {
	db.Storage
	revoke func() error
}

func (s *revokeBeforeClaimNextStore) ClaimNextReady(ctx context.Context, p db.ClaimNextReadyParams) (db.ClaimNextResult, error) {
	if err := s.revoke(); err != nil {
		return db.ClaimNextResult{}, err
	}
	return s.Storage.ClaimNextReady(ctx, p)
}

func TestClaimNextRevocationFence(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		wrapped := &revokeBeforeClaimNextStore{Storage: store}
		f := newProjectAccessFixture(t, wrapped)
		wrapped.revoke = func() error {
			_, err := store.SetTeamMembership(t.Context(), f.team.UID, "member", false, "admin")
			return err
		}

		status, _, body := f.request(t, http.MethodPost, fmt.Sprintf("/api/v1/projects/%d/actions/claim-next", f.public.ID),
			"member", map[string]any{"ttl_seconds": 60}, map[string]string{"Idempotency-Key": "run"})
		issue, err := store.IssueByID(t.Context(), f.visible.ID)
		require.NoError(t, err)
		assert.Nil(t, issue.Owner)
		for meta, err := range store.ExportMeta(t.Context()) {
			require.NoError(t, err)
			assert.False(t, strings.HasPrefix(meta.Key, db.ClaimNextMetadataPrefix), "unexpected receipt %q", meta.Key)
		}
		assertAPIError(t, status, body, http.StatusNotFound, "not_found")
	})
}
