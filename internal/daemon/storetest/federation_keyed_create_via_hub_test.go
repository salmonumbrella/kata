package storetest

import (
	"context"
	"encoding/json/v2"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/federation/federationtest"
	"go.kenn.io/kata/internal/federationsigning"
	"go.kenn.io/kata/internal/federationsigning/signingpolicy"
)

// Keep the ordinary offline and root-control fixture independent. The root
// needs the real enrollment IDs before its HTTP handler is constructed.
type viaHubSpoke struct {
	*keyedCreateNode
	enrollmentID int64
	mu           sync.Mutex
	calls        []string
}

func (s *viaHubSpoke) record(call string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, call)
}

func (s *viaHubSpoke) takeCalls() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	calls := s.calls
	s.calls = nil
	return calls
}

// The ordinary sync must really complete. The strict-admission fixture then
// records distinct synthetic timestamps when a fast empty sync lands inside a
// single millisecond; equal timestamp refusal is covered separately.
func (s *viaHubSpoke) syncForViaHub(t *testing.T) {
	t.Helper()
	s.syncOnce(t)
	ctx := t.Context()
	status, err := s.store.FederationSyncStatusByProject(ctx, s.project.ID)
	require.NoError(t, err)
	require.Nil(t, status.LastError)
	require.NotNil(t, status.LastPushStartedAt)
	require.NotNil(t, status.LastPushSuccessAt)
	require.False(t, status.LastPushSuccessAt.Before(*status.LastPushStartedAt))
	if !status.LastPushSuccessAt.After(*status.LastPushStartedAt) {
		now := status.LastPushSuccessAt.Truncate(time.Millisecond)
		require.NoError(t, s.store.RecordFederationSyncPushStarted(ctx, s.project.ID, now.Add(-time.Millisecond)))
		require.NoError(t, s.store.RecordFederationSyncPushSuccess(ctx, s.project.ID, now))
	}
}

func (s *viaHubSpoke) start(t *testing.T) {
	t.Helper()
	cfg := httpd.Config{DB: s.store, FederationCredentials: s.credentials}
	cfg.KeyedCreateClient = func(ctx context.Context, c config.FederationCredential) (*http.Client, error) {
		s.record("client")
		return federation.KeyedCreateHTTPClient(ctx, c)
	}
	unexpected := func(name string) error {
		t.Errorf("via-hub invoked %s", name)
		return errors.New("unexpected interactive federation operation")
	}
	cfg.FederationHubClient = func(context.Context, config.FederationCredential) (*http.Client, error) {
		return nil, unexpected("ordinary hub client")
	}
	cfg.FederationPushPending = func(context.Context, db.FederationBinding, config.FederationCredential) error {
		return unexpected("push")
	}
	cfg.FederationPullOnce = func(context.Context, db.FederationBinding, config.FederationCredential) error {
		return unexpected("pull")
	}
	cfg.FederationSyncOnce = func(context.Context, db.FederationBinding, config.FederationCredential) error {
		return unexpected("sync")
	}
	cfg.FederationWake = func() { _ = unexpected("wake") }
	cfg.FederationWakeProject = func(int64) { _ = unexpected("project wake") }
	srv := daemon.NewServer(cfg)
	t.Cleanup(func() { require.NoError(t, srv.Close()) })
	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.RequestURI() != daemontest.IssuesURL(s.project.ID)+":via-hub" {
			t.Errorf("unexpected spoke request %s %s", r.Method, r.URL.RequestURI())
		}
		srv.Handler().ServeHTTP(w, r)
	}))
	t.Cleanup(s.server.Close)
	s.server.Client().Timeout = 20 * time.Second
	s.server.Client().CheckRedirect = viaHubNoRedirect
}

func viaHubNoRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func (s *viaHubSpoke) submit(t *testing.T, in api.ViaHubBody) daemontest.HTTPResp {
	t.Helper()
	return daemontest.PostWithHeader(t, s.server, daemontest.IssuesURL(s.project.ID)+":via-hub", nil, in)
}

func viaHubInput() api.ViaHubBody {
	ordinary := keyedCreateInput()
	return api.ViaHubBody{
		Actor: ordinary.Body.Actor,
		Issue: api.KeyedIssue{Key: ordinary.IdempotencyKey, Title: ordinary.Body.Title, Body: ordinary.Body.Body},
	}
}

type viaHubFixture struct {
	hub    *keyedCreateNode
	spokes [2]*viaHubSpoke
	prefix string
}

func newViaHubFixture(t *testing.T, backend string, enabled, signed bool) *viaHubFixture {
	t.Helper()
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_WORKSPACE", filepath.Join(home, "workspace"))
	t.Setenv("KATA_AUTH_TOKEN", "")
	t.Setenv("KATA_TRUST_PRIVATE_NETWORK", "")
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	open := func() *keyedCreateNode {
		return &keyedCreateNode{
			store:       federationtest.OpenRelayMatrixStore(t, backend, false),
			credentials: daemontest.NewReplicaCredentialStore(),
		}
	}
	f := &viaHubFixture{hub: open()}
	h := f.hub
	project, err := h.store.CreateProject(ctx, "inventory")
	require.NoError(t, err)
	h.project = project
	root, err := h.store.EnableProjectFederation(ctx, project.ID, keyedCreateActor)
	require.NoError(t, err)
	require.Positive(t, root.ReplayHorizonEventID)
	f.prefix = daemontest.ProjectPath(project.ID) + "/federation/"

	// Reserve a loopback address before constructing the verifier. Each
	// credential pins the certificate issued by this test server.
	h.server = httptest.NewUnstartedServer(nil)
	t.Cleanup(func() { _ = h.server.Listener.Close() })
	base := "https://" + h.server.Listener.Addr().String()
	cfg := httpd.Config{DB: h.store, FederationCredentials: h.credentials}
	var keys []signingpolicy.Key
	var credentials [2]config.FederationCredential
	peers := make(map[string]*viaHubSpoke)
	for i := range f.spokes {
		s := &viaHubSpoke{keyedCreateNode: open()}
		f.spokes[i] = s
		require.NotEqual(t, h.store.InstanceUID(), s.store.InstanceUID())
		grant, err := h.store.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
			SpokeInstanceUID: s.store.InstanceUID(), ProjectID: &project.ID,
			Capabilities: "pull,push", Actor: keyedCreateActor,
		})
		require.NoError(t, err)
		s.enrollmentID = grant.Enrollment.ID
		require.Positive(t, s.enrollmentID)
		require.NotEmpty(t, grant.Token)
		peers["Bearer "+grant.Token] = s
		if enabled {
			cfg.KeyedCreateGrants = append(cfg.KeyedCreateGrants, config.KeyedCreateGrant{
				ProjectUID: project.UID, EnrollmentID: s.enrollmentID,
			})
		}
		credentials[i] = config.FederationCredential{
			HubURL: base, HubProjectID: project.ID, Token: grant.Token,
			Actor: keyedCreateActor, Capabilities: "pull,push",
		}
		if signed {
			env := fmt.Sprintf("TEST_KEYED_CREATE_SIGNING_%d", i)
			t.Setenv(env, strings.Repeat([]string{"a", "b"}[i], 64))
			source := signingpolicy.Source{KeyID: fmt.Sprintf("inventory-%d", i), KeyEnv: env, HubURL: base}
			credentials[i].Signing = &source
			keys = append(keys, signingpolicy.Key{Source: source, EnrollmentID: s.enrollmentID})
		}
	}
	require.Len(t, peers, 2)
	require.NotEqual(t, f.spokes[0].store.InstanceUID(), f.spokes[1].store.InstanceUID())
	require.NotEqual(t, f.spokes[0].enrollmentID, f.spokes[1].enrollmentID)
	if signed {
		state := filepath.Join(home, "replay.state")
		require.NoError(t, federationsigning.InitializeReplayState(state))
		verifier, err := federationsigning.NewVerifier(base, keys, state)
		require.NoError(t, err)
		verifier.SkipStartupForTest()
		cfg.FederationSigning = verifier
		cfg.FederationSigningRequired = true
	}
	srv := daemon.NewServer(cfg)
	t.Cleanup(func() { require.NoError(t, srv.Close()) })
	// Discard the caller's grant entries. The running server owns its copy.
	clear(cfg.KeyedCreateGrants)
	h.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s := peers[r.Header.Get("Authorization")]; s != nil {
			s.record(r.Method + " " + r.URL.RequestURI())
			if signed && (r.Header.Get("Signature") == "" || r.Header.Get("Signature-Input") == "") {
				t.Error("unsigned enrollment request in signed fixture")
			}
		} else if strings.HasPrefix(r.URL.Path, f.prefix) {
			t.Error("federation request without a fixture enrollment")
		}
		srv.Handler().ServeHTTP(w, r)
	})
	h.server.StartTLS()
	t.Cleanup(h.server.Close)
	require.Equal(t, base, h.server.URL)
	h.server.Client().Timeout = 20 * time.Second
	h.server.Client().CheckRedirect = viaHubNoRedirect
	certificate := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: h.server.Certificate().Raw}))
	for i, s := range f.spokes {
		// Make the local project row ID differ from the root's row ID.
		_, err := s.store.CreateProject(ctx, "local-only")
		require.NoError(t, err)
		local, err := s.store.CreateProjectWithUID(ctx, project.Name, project.UID)
		require.NoError(t, err)
		require.NotEqual(t, project.ID, local.ID)
		s.project = local
		binding, err := s.store.UpsertFederationBinding(ctx, db.FederationBinding{
			ProjectID: local.ID, Role: db.FederationRoleSpoke,
			HubURL: base, HubProjectID: project.ID, HubProjectUID: project.UID,
			ReplayHorizonEventID: root.ReplayHorizonEventID,
			PullCursorEventID:    root.ReplayHorizonEventID - 1,
			Actor:                keyedCreateActor, Enabled: true, PushEnabled: true,
		})
		require.NoError(t, err)
		require.True(t, binding.IsDirectSpoke())
		credentials[i].Certificate = certificate
		s.credentials.Put(local.UID, credentials[i])
		s.start(t)
		s.syncForViaHub(t)
		require.NotEmpty(t, s.takeCalls(), "initial sync must reach the real root")
		current, err := s.store.FederationBindingByProject(ctx, local.ID)
		require.NoError(t, err)
		require.GreaterOrEqual(t, current.PullCursorEventID, root.ReplayHorizonEventID)
		require.Zero(t, current.PushCursorEventID)
		status, err := s.store.FederationSyncStatusByProject(ctx, local.ID)
		require.NoError(t, err)
		require.NotNil(t, status.LastPullStartedAt)
		require.NotNil(t, status.LastPullSuccessAt)
		require.NotNil(t, status.LastPushStartedAt)
		require.NotNil(t, status.LastPushSuccessAt)
		require.False(t, status.LastPullSuccessAt.Before(*status.LastPullStartedAt))
		require.True(t, status.LastPushSuccessAt.After(*status.LastPushStartedAt))
		require.Nil(t, status.LastError)
		require.Nil(t, status.LastResetAt)
		s.requireCreates(t)
	}
	h.requireCreates(t)
	return f
}

func (f *viaHubFixture) requireExchange(t *testing.T, s *viaHubSpoke, prior string) {
	t.Helper()
	probe := "GET " + f.prefix + "keyed-create"
	if prior != "" {
		probe += "?receipt=" + url.QueryEscape(prior)
	}
	require.Equal(t, []string{"client", probe, "POST " + f.prefix + "issues:create-keyed"}, s.takeCalls())
}

func viaHubError(t *testing.T, r daemontest.HTTPResp, status int, code string) api.JSONMap {
	t.Helper()
	e := daemontest.AssertAPIError(t, r.Status, r.Body, status, code)
	require.Equal(t, status, e.Status)
	require.Equal(t, code, e.Error.Code)
	return e.Error.Data
}

func requireViaHubNotSent(t *testing.T, r daemontest.HTTPResp) {
	t.Helper()
	data := viaHubError(t, r, http.StatusConflict, "hub_create_not_sent")
	require.Equal(t, false, data["sent"])
	require.Equal(t, false, data["pending"])
}

func requireNoViaHubReceipt(t *testing.T, n *keyedCreateNode) {
	t.Helper()
	match, err := n.store.LookupIdempotency(t.Context(), n.project.ID, keyedCreateKey, time.Now().Add(-time.Hour))
	require.NoError(t, err)
	require.Nil(t, match)
}

func testViaHubDefaultOff(t *testing.T, backend string) {
	t.Helper()
	f := newViaHubFixture(t, backend, false, false)
	h, s := f.hub, f.spokes[0]
	in := viaHubInput()
	requireViaHubNotSent(t, s.submit(t, in))
	require.Equal(t, []string{"client", "GET " + f.prefix + "keyed-create"}, s.takeCalls())

	// Exercise the root's two default-denied routes with the native grant.
	cred, found, err := s.credentials.FederationCredential(t.Context(), s.project.UID)
	require.NoError(t, err)
	require.True(t, found)
	client, err := federation.KeyedCreateHTTPClient(t.Context(), cred)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.server.URL+f.prefix+"keyed-create", nil)
	require.NoError(t, err)
	response, err := client.Do(req)
	require.NoError(t, err)
	raw, readErr := io.ReadAll(io.LimitReader(response.Body, 64<<10))
	require.NoError(t, response.Body.Close())
	require.NoError(t, readErr)
	viaHubError(t, daemontest.HTTPResp{Status: response.StatusCode, Body: raw}, 403, "hub_create_denied")
	binding, err := h.store.FederationBindingByProject(ctx, h.project.ID)
	require.NoError(t, err)
	expected := api.KeyedCreateAuthority{
		Version: 1, ProjectID: h.project.ID, ProjectUID: h.project.UID,
		RootUID: h.store.InstanceUID(), SpokeUID: s.store.InstanceUID(),
		EnrollmentID: s.enrollmentID, Actor: keyedCreateActor, Horizon: binding.ReplayHorizonEventID,
	}
	denied := daemontest.PostWithHeader(t, h.server, f.prefix+"issues:create-keyed",
		map[string]string{"Authorization": "Bearer " + cred.Token},
		api.FederatedCreateBody{Expected: expected, Issue: in.Issue})
	viaHubError(t, denied, 403, "hub_create_denied")
	require.Equal(t, []string{"GET " + f.prefix + "keyed-create", "POST " + f.prefix + "issues:create-keyed"}, s.takeCalls())
	h.requireCreates(t)
	requireNoViaHubReceipt(t, h)
	for _, spoke := range f.spokes {
		spoke.requireCreates(t)
		requireNoViaHubReceipt(t, spoke.keyedCreateNode)
		require.Empty(t, spoke.takeCalls())
	}
}

func testViaHubUnsettled(t *testing.T, backend string) {
	t.Helper()
	f := newViaHubFixture(t, backend, true, false)
	s := f.spokes[0]
	// A real unkeyed local issue leaves a pending push. Its receipt cannot
	// explain a refusal for the separate coordinated key.
	_, local, err := s.store.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: s.project.ID, Title: keyedCreateTitle, Body: keyedCreateBody, Author: keyedCreateActor,
	})
	require.NoError(t, err)
	require.Equal(t, s.store.InstanceUID(), local.OriginInstanceUID)
	checkPending := func() {
		t.Helper()
		count, high, err := s.store.PendingFederationPushStats(t.Context(), s.project.ID, s.store.InstanceUID(), 0)
		require.NoError(t, err)
		require.Equal(t, int64(1), count)
		require.Equal(t, local.ID, high)
		s.requireCreates(t, local)
		requireNoViaHubReceipt(t, s.keyedCreateNode)
	}
	checkPending()
	requireViaHubNotSent(t, s.submit(t, viaHubInput()))
	require.Empty(t, s.takeCalls(), "unsettled work must refuse before client construction or a probe")
	checkPending()
	f.hub.requireCreates(t)
	requireNoViaHubReceipt(t, f.hub)
	f.spokes[1].requireCreates(t)
	require.Empty(t, f.spokes[1].takeCalls())
}

func testViaHubParticipants(t *testing.T, backend string, signed bool) {
	t.Helper()
	f := newViaHubFixture(t, backend, true, signed)
	h := f.hub
	in := viaHubInput()
	var responses [2]daemontest.HTTPResp
	// Parallel child tests join before the enclosing Run returns. Neither
	// spoke performs another sync until both requests have finished.
	t.Run("pending", func(t *testing.T) {
		for i, s := range f.spokes {
			t.Run([]string{"a", "b"}[i], func(t *testing.T) {
				t.Parallel()
				responses[i] = s.submit(t, in)
			})
		}
	})
	var pending [2]api.JSONMap
	for i, s := range f.spokes {
		pending[i] = viaHubError(t, responses[i], http.StatusServiceUnavailable, "hub_create_pending")
		f.requireExchange(t, s, "")
		s.requireCreates(t)
		requireNoViaHubReceipt(t, s.keyedCreateNode)
		local, err := s.store.MaxLocalOriginEventID(t.Context(), s.project.ID)
		require.NoError(t, err)
		require.Zero(t, local)
	}
	match, err := h.store.LookupIdempotency(t.Context(), h.project.ID, keyedCreateKey, time.Now().Add(-time.Hour))
	require.NoError(t, err)
	require.NotNil(t, match)
	original := match.Event
	require.NotEmpty(t, original.UID)
	require.NotEmpty(t, original.ContentHash)
	require.NotNil(t, original.IssueUID)
	require.Equal(t, match.IssueUID, *original.IssueUID)
	require.Equal(t, h.store.InstanceUID(), original.OriginInstanceUID)
	require.Equal(t, h.project.UID, original.ProjectUID)
	require.Equal(t, keyedCreateActor, original.Actor)
	h.requireCreates(t, original)
	h.requireReceipt(t, original)
	for _, data := range pending {
		require.Equal(t, true, data["sent"])
		require.Equal(t, true, data["pending"])
		require.Equal(t, h.project.UID, data["project_uid"])
		require.Equal(t, match.IssueUID, data["issue_uid"])
		require.Equal(t, original.UID, data["event_uid"])
		require.IsType(t, false, data["reused"])
	}
	require.NotEqual(t, pending[0]["reused"], pending[1]["reused"], "one creation and one reuse")
	before, err := h.store.IssueByUID(t.Context(), match.IssueUID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Nil(t, before.Owner)

	// Ownership remains a separate root-local conditional mutation.
	path := daemontest.IssueURLRef(h.project.ID, before.UID, "actions/claim")
	claim := func(actor string) daemontest.HTTPResp {
		t.Helper()
		return daemontest.PostWithHeader(t, h.server, path, nil,
			map[string]any{"actor": actor, "if_unowned": true, "ttl_seconds": 300})
	}
	winner := claim("worker-a")
	daemontest.RequireOK(t, winner)
	var granted api.ClaimResponse
	require.NoError(t, json.Unmarshal(winner.Body, &granted.Body))
	require.True(t, granted.Body.Changed)
	require.Equal(t, before.UID, granted.Body.Issue.UID)
	require.NotNil(t, granted.Body.Issue.Owner)
	require.Equal(t, "worker-a", *granted.Body.Issue.Owner)
	require.Greater(t, granted.Body.Issue.Revision, before.Revision)
	viaHubError(t, claim("worker-b"), http.StatusConflict, "already_claimed")

	for _, s := range f.spokes {
		s.requireCreates(t)
		require.Empty(t, s.takeCalls())
		// This is the only delivery mechanism. It uses the baseline's real
		// bounded sync and the spoke's independently enrolled credential.
		s.syncForViaHub(t)
		require.NotEmpty(t, s.takeCalls(), "normal replication must reach the root")
		s.requireCreates(t, original)
		s.requireReceipt(t, original)
		current, err := s.store.IssueByUID(t.Context(), before.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		require.NotNil(t, current.Owner)
		require.Equal(t, "worker-a", *current.Owner)
		replay := keyedCreateResult(t, s.submit(t, in))
		f.requireExchange(t, s, original.UID)
		require.False(t, replay.Body.Changed)
		require.True(t, replay.Body.Reused)
		require.Nil(t, replay.Body.Event)
		require.NotNil(t, replay.Body.OriginalEvent)
		e := replay.Body.OriginalEvent
		require.Equal(t, original.UID, e.UID)
		require.Equal(t, original.IssueUID, e.IssueUID)
		require.Equal(t, original.OriginInstanceUID, e.OriginInstanceUID)
		require.Equal(t, original.ContentHash, e.ContentHash)
		require.Equal(t, original.Payload, e.Payload)
		require.Equal(t, "issue.created", e.Type)
		require.Equal(t, s.project.ID, e.ProjectID)
		require.Equal(t, current.UID, replay.Body.Issue.UID)
		require.Equal(t, current.ID, replay.Body.Issue.ID)
		require.Equal(t, current.ShortID, replay.Body.Issue.ShortID)
		require.Equal(t, s.project.ID, replay.Body.Issue.ProjectID)
		require.Equal(t, current.Revision, replay.Body.Issue.Revision)
		require.Equal(t, current.Owner, replay.Body.Issue.Owner)
	}

	changed := in
	changed.Issue.Title = "Prepare the monthly inventory report"
	viaHubError(t, f.spokes[0].submit(t, changed), http.StatusConflict, "idempotency_mismatch")
	f.requireExchange(t, f.spokes[0], original.UID)
	for _, n := range []*keyedCreateNode{h, f.spokes[0].keyedCreateNode, f.spokes[1].keyedCreateNode} {
		n.requireCreates(t, original)
		n.requireReceipt(t, original)
		issue, err := n.store.IssueByUID(t.Context(), before.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		require.NotNil(t, issue.Owner)
		require.Equal(t, "worker-a", *issue.Owner)
		assignments, err := n.store.EventsAfter(t.Context(), db.EventsAfterParams{
			ProjectID: n.project.ID, IssueUID: before.UID, Types: []string{"issue.assigned"}, Limit: 2,
		})
		require.NoError(t, err)
		require.Len(t, assignments, 1)
	}
	for _, s := range f.spokes {
		require.Empty(t, s.takeCalls())
		local, err := s.store.MaxLocalOriginEventID(t.Context(), s.project.ID)
		require.NoError(t, err)
		require.Zero(t, local)
	}
}

func TestFederationKeyedCreateViaHub(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			if backend == "postgres" && testing.Short() {
				t.Skip("requires PostgreSQL")
			}
			t.Run("default_off", func(t *testing.T) { testViaHubDefaultOff(t, backend) })
			t.Run("unsettled", func(t *testing.T) { testViaHubUnsettled(t, backend) })
			t.Run("enabled", func(t *testing.T) { testViaHubParticipants(t, backend, false) })
			t.Run("signed", func(t *testing.T) { testViaHubParticipants(t, backend, true) })
		})
	}
}
