package daemon_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/federationsigning"
	"go.kenn.io/kata/internal/federationsigning/signingpolicy"
	"go.kenn.io/kata/internal/httpurl"
	"go.kenn.io/kata/internal/testenv"
)

func reservationJob(t *testing.T, store db.Storage, p db.Project) db.CronJob {
	t.Helper()
	def := cronHTTPDefinition(t)
	j, _, err := store.PutCronJob(t.Context(), db.PutCronJob{ProjectID: p.ID, Name: "Review", Actor: "worker", Definition: def})
	require.NoError(t, err)
	return j
}

func reservationPath(id int64, run string) string {
	return fmt.Sprintf("/api/v1/projects/%d/cron/reservations/%s", id, run)
}

func TestCronReservationOwner(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("owner-token"))
	p := seedProject(t, env, "example-project")
	job := reservationJob(t, env.DB, p)
	run := cronHTTPUID(t)
	path := reservationPath(p.ID, run)
	body := api.CronReservationBody{JobUID: job.UID, DefinitionEventUID: job.DefinitionEventUID, OccurrenceKey: "2030-01-02T03:04:05Z", Actor: "worker"}
	resp, raw := envDoRaw(t, env, http.MethodGet, path, nil, bearer("owner-token"))
	require.Equal(t, 200, resp.StatusCode, string(raw))
	require.Contains(t, string(raw), `"status":"absent"`)
	for _, retry := range []bool{false, true} {
		resp, raw = envDoRaw(t, env, http.MethodPut, path, body, bearer("owner-token"))
		require.Equal(t, 200, resp.StatusCode, string(raw))
		var out api.CronReservationResponseBody
		require.NoError(t, json.Unmarshal(raw, &out))
		require.Equal(t, retry, out.Replayed)
		require.NotNil(t, out.Grant)
		require.Equal(t, run, out.Grant.RunUID)
	}
	for field, change := range map[string]func(*api.CronReservationBody){
		"actor":                func(b *api.CronReservationBody) { b.Actor = "" },
		"job_uid":              func(b *api.CronReservationBody) { b.JobUID = "invalid" },
		"definition_event_uid": func(b *api.CronReservationBody) { b.DefinitionEventUID = "invalid" },
		"executor_label":       func(b *api.CronReservationBody) { b.ExecutorLabel = strings.Repeat("é", 129) },
	} {
		invalid := body
		change(&invalid)
		resp, raw = envDoRaw(t, env, http.MethodPut, path, invalid, bearer("owner-token"))
		assertAPIError(t, resp.StatusCode, raw, 400, "validation")
		require.Contains(t, string(raw), field)
	}
	body.ExecutorLabel = "changed"
	resp, raw = envDoRaw(t, env, http.MethodPut, path, body, bearer("owner-token"))
	assertAPIError(t, resp.StatusCode, raw, 409, "cron_reservation_identity_conflict")
	resp, raw = envDoRaw(t, env, http.MethodPut, reservationPath(p.ID, cronHTTPUID(t)), body, bearer("owner-token"))
	assertAPIError(t, resp.StatusCode, raw, 409, "cron_occurrence_reserved")
	require.Contains(t, string(raw), run)
	// A damaged grant is never an authoritative absence.
	_, err := env.DB.ExecContext(t.Context(), `UPDATE cron_reservations SET actor='' WHERE run_uid=$1`, run)
	require.NoError(t, err)
	resp, raw = envDoRaw(t, env, http.MethodGet, path, nil, bearer("owner-token"))
	assertAPIError(t, resp.StatusCode, raw, 503, "cron_reservation_pending")
}

type reservationNode struct {
	*testenv.Env
	project db.Project
	creds   *replicaCredentialStore
	keys    []signingpolicy.Key
	scope   *federationPollScopeStore
}

func newReservationNode(t *testing.T, name string, parent *reservationNode, pin db.RootKeyPin, serve bool) *reservationNode {
	t.Helper()
	ctx := t.Context()
	store, err := sqlitestore.Open(ctx, filepath.Join(t.TempDir(), "node.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	node := &reservationNode{Env: &testenv.Env{DB: store, URL: "https://" + name + ".example"}, creds: newReplicaCredentialStore()}
	if parent == nil {
		node.project, err = store.CreateProject(ctx, "root-project")
		require.NoError(t, err)
		_, err = store.EnableProjectFederation(ctx, node.project.ID, "worker")
		require.NoError(t, err)
		return node
	}
	_, err = store.CreateProject(ctx, "other-project")
	require.NoError(t, err)
	p, err := store.CreateProjectWithUID(ctx, "spoke-project", parent.project.UID)
	require.NoError(t, err)
	node.project = p
	actor := name + "-member"
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: p.ID, Role: db.FederationRoleSpoke, HubURL: parent.URL, HubProjectID: parent.project.ID, HubProjectUID: p.UID, Actor: actor, PushEnabled: true, Enabled: true})
	require.NoError(t, err)
	var grant db.CreatedFederationEnrollment
	if pin.AuthorityUID == "" {
		grant, err = parent.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{SpokeInstanceUID: store.InstanceUID(), ProjectID: &parent.project.ID, Capabilities: "pull,push", Actor: actor})
		require.NoError(t, err)
	} else {
		token, _, err := parent.DB.CreateAPIToken(ctx, db.CreateAPITokenParams{PlaintextToken: name + "-test-parent-token", Actor: actor, AdminActor: "admin"})
		require.NoError(t, err)
		grant, err = parent.DB.CreateRelayEnrollment(ctx, db.CreateRelayEnrollmentParams{ProjectID: parent.project.ID, ParentTokenID: token.ID, SpokeInstanceUID: store.InstanceUID(), ProtocolVersion: db.RelayProtocolVersion, ServeDownstream: serve})
		require.NoError(t, err)
		require.NoError(t, store.PinRootAuthority(ctx, pin))
		path := []string{pin.AuthorityUID}
		if parent.DB.InstanceUID() != pin.AuthorityUID {
			path = append(path, parent.DB.InstanceUID())
		}
		_, err = store.SetRelayBindingConfig(ctx, p.ID, db.RelayBindingConfig{ProtocolVersion: db.RelayProtocolVersion, BindingUID: grant.Enrollment.RelayBindingUID, UpstreamInstanceUID: parent.DB.InstanceUID(), AuthorityUID: pin.AuthorityUID, HubPath: append(path, store.InstanceUID()), LocalActor: actor, ServeDownstream: serve, ResetEpoch: 1})
		require.NoError(t, err)
	}
	src := signingpolicy.Source{KeyID: name + "-key", KeyEnv: "TEST_CRON_" + strings.ToUpper(name)}
	t.Setenv(src.KeyEnv, strings.Repeat(name, 64))
	parent.keys = append(parent.keys, signingpolicy.Key{Source: src, EnrollmentID: grant.Enrollment.ID})
	require.NoError(t, node.creds.StoreFederationCredential(ctx, p.UID, config.FederationCredential{HubURL: parent.URL, HubProjectID: parent.project.ID, Token: grant.Token, Capabilities: "pull,push", Actor: actor, Signing: &src}))
	return node
}

func (n *reservationNode) start(t *testing.T, mode string, restricted bool) http.Handler {
	t.Helper()
	n.scope = &federationPollScopeStore{Storage: n.DB}
	cfg := daemon.ServerConfig{DB: n.scope, FederationCredentials: n.creds, FederationHubClient: federation.CredentialHTTPClient, CronExecution: config.CronConfig{ReplicaExecute: mode}}
	if len(n.keys) > 0 {
		state := filepath.Join(t.TempDir(), "replay.state")
		require.NoError(t, federationsigning.InitializeReplayState(state))
		v, err := federationsigning.NewVerifier(n.URL, n.keys, state)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, v.Close()) })
		cfg.FederationSigning = v
	}
	server := daemon.NewServer(cfg)
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	n.HTTP = newLoopbackTestServer(t, server.Handler()).Client()
	if !restricted {
		return server.Handler()
	}
	h, err := server.HandlerFor(daemon.ListenerPolicy{Kind: daemon.ListenerFederation})
	require.NoError(t, err)
	return h
}

type rebindAfterAdmission struct{ db.Storage }

func (s rebindAfterAdmission) AdmitCronReservationForward(ctx context.Context, id int64, projectUID string, access db.CronAccessCheck) error {
	if err := s.Storage.AdmitCronReservationForward(ctx, id, projectUID, access); err != nil {
		return err
	}
	b, err := s.FederationBindingByProject(ctx, id)
	if err != nil {
		return err
	}
	b.PushEnabled = false
	_, err = s.UpsertFederationBinding(ctx, b)
	return err
}

// Two signed installations contend on the same wall-clock occurrence through
// different listeners. Only the root has rows, even if its reply is lost.
func TestCronReservationSignedForward(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		root := newReservationNode(t, "root", nil, db.RootKeyPin{}, false)
		p := root.project
		job := reservationJob(t, root.DB, p)
		public, _, err := ed25519.GenerateKey(nil)
		require.NoError(t, err)
		pin := db.RootKeyPin{ProjectUID: p.UID, AuthorityUID: root.DB.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}
		require.NoError(t, root.DB.PinRootAuthority(ctx, pin))
		direct := newReservationNode(t, "direct", root, db.RootKeyPin{}, false)
		relay := newReservationNode(t, "relay", root, pin, true)
		leaf := newReservationNode(t, "leaf", relay, pin, false)
		hub := root.start(t, "all", true)
		mid := relay.start(t, "none", false)
		direct.start(t, "all", false)
		leaf.start(t, "all", false)
		var mode string
		var rootRequests atomic.Int32
		prev := httpurl.RemoteTransport
		t.Cleanup(func() { httpurl.RemoteTransport = prev })
		httpurl.RemoteTransport = httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.Host {
			case "relay.example":
				mid.ServeHTTP(w, r)
			case "root.example":
				rootRequests.Add(1)
				switch mode {
				case "lost":
					hub.ServeHTTP(httptest.NewRecorder(), r)
					http.Error(w, "lost", http.StatusServiceUnavailable)
				case "old":
					http.NotFound(w, r)
				case "malformed":
					_, _ = w.Write([]byte(`{"status":"granted"}`))
				case "offline":
					http.Error(w, "offline", http.StatusServiceUnavailable)
				default:
					hub.ServeHTTP(w, r)
				}
			default:
				t.Errorf("unexpected forwarding origin %q", r.Host)
			}
		})).Client().Transport
		time.Sleep(federationsigning.Quarantine)
		body := api.CronReservationBody{JobUID: job.UID, DefinitionEventUID: job.DefinitionEventUID, OccurrenceKey: "2030-01-02T03:04:05Z", Actor: "worker"}
		payload, err := json.Marshal(body)
		require.NoError(t, err)
		var results [2]struct {
			code int
			raw  []byte
			run  string
			err  error
		}
		var wg sync.WaitGroup
		for i, n := range []*reservationNode{direct, leaf} {
			out := &results[i]
			out.run = cronHTTPUID(t)
			req, err := http.NewRequestWithContext(ctx, http.MethodPut, n.URL+reservationPath(n.project.ID, out.run), bytes.NewReader(payload))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")
			wg.Go(func() {
				resp, err := n.HTTP.Do(req)
				if err != nil {
					out.err = err
					return
				}
				defer func() { _ = resp.Body.Close() }()
				out.code = resp.StatusCode
				out.raw, out.err = io.ReadAll(resp.Body)
			})
		}
		wg.Wait()
		winner, loser := results[0], results[1]
		require.NoError(t, winner.err)
		require.NoError(t, loser.err)
		if loser.code == 200 {
			winner, loser = loser, winner
		}
		require.Equal(t, 200, winner.code, string(winner.raw))
		assertAPIError(t, loser.code, loser.raw, 409, "cron_occurrence_reserved")
		require.Contains(t, string(loser.raw), winner.run)
		for _, n := range []*reservationNode{direct, leaf, relay} {
			var count int
			require.NoError(t, n.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM cron_reservations`).Scan(&count))
			require.Zero(t, count)
		}
		// Route changes after admission must prevent credential use, even
		// when the original destination would still accept the request.
		rebound := daemon.NewServer(daemon.ServerConfig{DB: rebindAfterAdmission{direct.DB}, FederationCredentials: direct.creds, FederationHubClient: federation.CredentialHTTPClient, CronExecution: config.CronConfig{ReplicaExecute: "all"}})
		t.Cleanup(func() { require.NoError(t, rebound.Close()) })
		direct.HTTP = newLoopbackTestServer(t, rebound.Handler()).Client()
		before := rootRequests.Load()
		changed, detail := envDoRaw(t, direct.Env, http.MethodPut, reservationPath(direct.project.ID, cronHTTPUID(t)), body, nil)
		assertAPIError(t, changed.StatusCode, detail, 503, "cron_reservation_pending")
		require.Equal(t, before, rootRequests.Load(), "rebound request reached the former root")
		binding, err := direct.DB.FederationBindingByProject(ctx, direct.project.ID)
		require.NoError(t, err)
		require.False(t, binding.PushEnabled)
		run := cronHTTPUID(t)
		path := reservationPath(leaf.project.ID, run)
		body.OccurrenceKey = "2030-01-02T03:04:06Z"
		for _, mode = range []string{"offline", "old", "malformed", "lost"} {
			resp, raw := envDoRaw(t, leaf.Env, http.MethodPut, path, body, nil)
			assertAPIError(t, resp.StatusCode, raw, 503, "cron_reservation_pending")
		}
		mode = ""
		assert.Zero(t, root.scope.anonymousLists.Swap(0), "signed PUT listed projects")
		resp, raw := envDoRaw(t, leaf.Env, http.MethodGet, path, nil, nil)
		require.Equal(t, 200, resp.StatusCode, string(raw))
		require.Contains(t, string(raw), "leaf-member")
		require.Zero(t, root.scope.anonymousLists.Load(), "signed GET listed projects")
		edited, _, err := root.DB.PutCronJob(ctx, db.PutCronJob{ProjectID: p.ID, UID: job.UID, ExpectedEventUID: job.DefinitionEventUID, Definition: job.Definition, Actor: "worker", Name: "Edited"})
		require.NoError(t, err)
		// The authority can rule out a fresh grant. A relay must not
		// convert that answer to a retryable transport failure.
		old := body
		old.OccurrenceKey = "2030-01-02T03:04:09Z"
		resp, raw = envDoRaw(t, leaf.Env, http.MethodPut, reservationPath(leaf.project.ID, cronHTTPUID(t)), old, nil)
		assertAPIError(t, resp.StatusCode, raw, 409, "cron_reservation_stale_definition")
		require.Contains(t, string(raw), "Refresh")
		paused, err := root.DB.SetCronProjectPause(ctx, db.SetCronProjectPauseIn{ProjectID: p.ID, Actor: "worker", Paused: true})
		require.NoError(t, err)
		_, err = root.DB.SetCronProjectPause(ctx, db.SetCronProjectPauseIn{ProjectID: p.ID, Actor: "worker", DiscardMissed: true, ExpectedRevision: &paused.Project.Revision})
		require.NoError(t, err)
		old.DefinitionEventUID = edited.DefinitionEventUID
		old.OccurrenceKey = "1999-01-01T00:00:00Z"
		resp, raw = envDoRaw(t, leaf.Env, http.MethodPut, reservationPath(leaf.project.ID, cronHTTPUID(t)), old, nil)
		assertAPIError(t, resp.StatusCode, raw, 409, "cron_occurrence_discarded")
		require.Contains(t, string(raw), "Skip")
		// The leaf has synced the edit, so the original revision can no
		// longer prove its eligibility. Retrying still recovers its grant.
		local := db.CronJobExport(edited)
		local.ProjectID = leaf.project.ID
		local.Author = "leaf-member"
		tx, err := leaf.DB.BeginTx(ctx, nil)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		require.NoError(t, db.ReplayCronRecord(ctx, tx, &local, false))
		require.NoError(t, tx.Commit())
		leaf.start(t, "owned", false)
		resp, raw = envDoRaw(t, leaf.Env, http.MethodPut, path, body, nil)
		require.Equal(t, 200, resp.StatusCode, string(raw))
		require.Contains(t, string(raw), `"replayed":true`)
		fresh := cronHTTPUID(t)
		body.OccurrenceKey = "2030-01-02T03:04:07Z"
		// An unrelated local observation with that run UID may finish, but
		// it cannot grant permission to reserve a fresh occurrence.
		_, err = leaf.DB.ObserveCronRun(ctx, db.ObserveCronRun{ProjectID: leaf.project.ID, UID: fresh, JobUID: &local.UID, DefinitionEventUID: &local.DefinitionEventUID, Actor: "leaf-member", OccurrenceKey: &body.OccurrenceKey, Status: "succeeded", Summary: cron.Summary{Version: 1}})
		require.NoError(t, err)
		resp, raw = envDoRaw(t, leaf.Env, http.MethodPut, reservationPath(leaf.project.ID, fresh), body, nil)
		assertAPIError(t, resp.StatusCode, raw, 403, "cron_execution_not_enabled")
		_, _, err = root.DB.SetCronAccessPolicy(ctx, db.ProjectCronAccessPolicy{ProjectUID: p.UID, Define: db.CronGrant{Mode: "any"}, Observe: db.CronGrant{Mode: "teams", TeamUIDs: []string{}}}, "owner")
		require.NoError(t, err)
		resp, raw = envDoRaw(t, leaf.Env, http.MethodGet, path, nil, nil)
		assertAPIError(t, resp.StatusCode, raw, 403, "cron_permission_denied")
	})
}

func TestCronReservationLegacyOwner(t *testing.T) {
	env := testenv.New(t)
	p := seedProject(t, env, "example-project")
	job := reservationJob(t, env.DB, p)
	_, err := env.DB.ExecContext(t.Context(), `DELETE FROM meta WHERE key=$1`, db.CronOwnerPrefix+p.UID)
	require.NoError(t, err)
	path := reservationPath(p.ID, cronHTTPUID(t))
	body := api.CronReservationBody{JobUID: job.UID, DefinitionEventUID: job.DefinitionEventUID, OccurrenceKey: "2030-01-02T03:04:05Z", Actor: "worker"}
	resp, raw := envDoRaw(t, env, http.MethodPut, path, body, nil)
	assertAPIError(t, resp.StatusCode, raw, 503, "cron_reservation_pending")
	for _, instance := range []string{cronHTTPUID(t), env.DB.InstanceUID()} {
		server := daemon.NewServer(daemon.ServerConfig{DB: env.DB, CronExecution: config.CronConfig{ReservationOwners: []config.CronReservationOwner{{ProjectUID: p.UID, InstanceUID: instance}}}})
		t.Cleanup(func() { require.NoError(t, server.Close()) })
		srv := httptest.NewServer(server.Handler())
		t.Cleanup(srv.Close)
		resp, raw = envDoRaw(t, &testenv.Env{URL: srv.URL, HTTP: srv.Client(), DB: env.DB}, http.MethodPut, path, body, nil)
		if instance != env.DB.InstanceUID() {
			assertAPIError(t, resp.StatusCode, raw, 503, "cron_reservation_pending")
		} else {
			require.Equal(t, 200, resp.StatusCode, string(raw))
		}
	}
	resp, raw = envDoRaw(t, env, http.MethodPut, path, body, nil)
	require.Equal(t, 200, resp.StatusCode, string(raw))
	require.Contains(t, string(raw), `"replayed":true`)
}

func TestCronReservationMerge(t *testing.T) {
	env := testenv.New(t)
	source := seedProject(t, env, "source")
	target := seedProject(t, env, "target")
	job := reservationJob(t, env.DB, source)
	run := cronHTTPUID(t)
	_, err := env.DB.ReserveCronOccurrence(t.Context(), source.ID, db.CronReservation{ProjectUID: source.UID, JobUID: job.UID, DefinitionEventUID: job.DefinitionEventUID, OccurrenceKey: "2030-01-02T03:04:05Z", Actor: "worker", RunUID: run}, db.CronReservationOptions{})
	require.NoError(t, err)
	_, err = env.DB.ExecContext(t.Context(), `DELETE FROM meta WHERE key=$1`, db.CronOwnerPrefix+target.UID)
	require.NoError(t, err)
	path := fmt.Sprintf("/api/v1/projects/%d/merge", target.ID)
	body := map[string]any{"source_project_id": source.ID, "actor": "worker"}
	resp, raw := envDoRaw(t, env, http.MethodPost, path, body, nil)
	assertAPIError(t, resp.StatusCode, raw, 409, "project_merge_cron_reservations")
	server := daemon.NewServer(daemon.ServerConfig{DB: env.DB, CronExecution: config.CronConfig{ReservationOwners: []config.CronReservationOwner{{ProjectUID: target.UID, InstanceUID: env.DB.InstanceUID()}}}})
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	srv := httptest.NewServer(server.Handler())
	t.Cleanup(srv.Close)
	resp, raw = envDoRaw(t, &testenv.Env{URL: srv.URL, HTTP: srv.Client(), DB: env.DB}, http.MethodPost, path, body, nil)
	require.Equal(t, 200, resp.StatusCode, string(raw))
	resp, raw = envDoRaw(t, env, http.MethodGet, reservationPath(target.ID, run), nil, nil)
	require.Equal(t, 200, resp.StatusCode, string(raw))
	require.Contains(t, string(raw), `"status":"granted"`)
}

func TestCronReservationRemoteOwner(t *testing.T) {
	env := testenv.New(t)
	p := seedProject(t, env, "example-project")
	job := reservationJob(t, env.DB, p)
	_, _, err := env.DB.SetCronAccessPolicy(t.Context(), db.ProjectCronAccessPolicy{ProjectUID: p.UID, Define: db.CronGrant{Mode: "any"}, Observe: db.CronGrant{Mode: "teams", TeamUIDs: []string{}}}, "owner")
	require.NoError(t, err)
	server := daemon.NewServer(daemon.ServerConfig{DB: env.DB, Auth: config.AuthConfig{Token: "owner-token"}})
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	run := cronHTTPUID(t)
	body, err := json.Marshal(api.CronReservationBody{JobUID: job.UID, DefinitionEventUID: job.DefinitionEventUID, OccurrenceKey: "2030-01-02T03:04:05Z", Actor: "worker"})
	require.NoError(t, err)
	for _, method := range []string{http.MethodPut, http.MethodGet} {
		req := httptest.NewRequestWithContext(t.Context(), method, reservationPath(p.ID, run), strings.NewReader(string(body)))
		req.RemoteAddr = "192.0.2.10:1234"
		req.Header.Set("Authorization", "Bearer owner-token")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, req)
		require.Equal(t, 200, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), run)
		body = nil
	}
}

func TestCronReservationBrowserSession(t *testing.T) {
	const origin = "http://127.0.0.1:27123"
	d := openTestDB(t)
	p, err := d.db.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	job := reservationJob(t, d.db, p)
	auth := config.AuthConfig{Token: "owner-token"}
	manager, err := daemon.NewWebSessionManager(daemon.WebSessionManagerConfig{
		Origin: origin, InstanceID: "instance_a", Writable: true, Updates: "sse", Auth: auth, DB: d.db,
	})
	require.NoError(t, err)
	session, err := manager.Login(t.Context(), auth.Token, "/kata")
	require.NoError(t, err)
	server := daemon.NewServer(daemon.ServerConfig{DB: d.db, Auth: auth, WebSessions: manager})
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	handler, err := server.HandlerFor(daemon.ListenerPolicy{Kind: daemon.ListenerBrowser, Origin: origin, RequireBrowserSession: true})
	require.NoError(t, err)
	run := cronHTTPUID(t)
	body, err := json.Marshal(api.CronReservationBody{JobUID: job.UID, DefinitionEventUID: job.DefinitionEventUID, OccurrenceKey: "2030-01-02T03:04:05Z", Actor: "worker"})
	require.NoError(t, err)
	for _, method := range []string{http.MethodPut, http.MethodGet} {
		req := httptest.NewRequestWithContext(t.Context(), method, origin+reservationPath(p.ID, run), bytes.NewReader(body))
		req.Header.Set("Origin", origin)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Kata-Web-Session", session.Session)
		req.Header.Set("X-Kata-CSRF", session.CSRF)
		req.AddCookie(manager.Cookie(session.Cookie))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		require.Equal(t, 200, rec.Code, "%s: %s", method, rec.Body.String())
		var out api.CronReservationResponseBody
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
		require.NotNil(t, out.Grant)
		require.Equal(t, run, out.Grant.RunUID)
		body = nil
	}
}

func TestCronReservationHostActor(t *testing.T) {
	d := openTestDB(t)
	p, err := d.db.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	job := reservationJob(t, d.db, p)
	server := daemon.NewServer(daemon.ServerConfig{DB: d.db, HostAccess: closeEvidenceHostAccess{}})
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	run := cronHTTPUID(t)
	body, err := json.Marshal(api.CronReservationBody{JobUID: job.UID, DefinitionEventUID: job.DefinitionEventUID, OccurrenceKey: "2030-01-02T03:04:05Z", Actor: "supplied-actor"})
	require.NoError(t, err)
	ctx := daemon.WithPrincipal(t.Context(), daemon.Principal{Kind: daemon.PrincipalHost, Actor: "operator", Subject: "host-user"})
	req := httptest.NewRequestWithContext(ctx, http.MethodPut, reservationPath(p.ID, run), bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	grant, err := d.db.CronReservation(t.Context(), p.ID, p.UID, run, db.CronReservationOptions{})
	require.NoError(t, err)
	require.Equal(t, "operator", grant.Actor)
}
