package daemon_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestCronReservationForward(t *testing.T) {
	f := newCronForwardFixture(t, nil)
	id := cronHTTPUID(t)
	path := fmt.Sprintf("/api/v1/projects/%d/cron/jobs/%s", f.sp.ID, id)
	resp, raw := f.put(t, id, "")
	require.Equal(t, 200, resp.StatusCode, string(raw))
	path += "/reservation"
	run := cronHTTPUID(t)
	key := "request:" + cronHTTPUID(t)
	body := map[string]string{"actor": "worker", "run_uid": run, "occurrence_key": key}
	for _, replayed := range []string{"false", "true"} {
		resp, raw = envDoRaw(t, f.target, "PUT", path, body, nil)
		require.Equal(t, 200, resp.StatusCode, string(raw))
		require.Contains(t, string(raw), `"replayed":`+replayed)
		resp, raw = envDoRaw(t, f.target, "GET", path+"?occurrence_key="+key, nil, nil)
		require.Equal(t, 200, resp.StatusCode, string(raw))
		require.Contains(t, string(raw), run)
	}
	body["run_uid"] = cronHTTPUID(t)
	resp, raw = envDoRaw(t, f.target, "PUT", path, body, nil)
	require.Equal(t, 409, resp.StatusCode, string(raw))
	require.Contains(t, string(raw), run)
	got, err := f.hub.DB.CronReservation(t.Context(), db.CronReservationParams{ProjectID: f.hp.ID, JobUID: id, OccurrenceKey: key})
	require.NoError(t, err)
	require.Equal(t, "tester", got.Winner.Actor)
	hubPath := fmt.Sprintf("/api/v1/projects/%d/cron/jobs/%s/reservation", f.hp.ID, id)
	resp, raw = envDoRaw(t, f.hub, "PUT", hubPath, body, nil)
	require.Equal(t, 409, resp.StatusCode, string(raw))
	require.Contains(t, string(raw), run)
}

func TestCronReservationUncertain(t *testing.T) {
	f := newCronForwardFixture(t, nil)
	id, run := cronHTTPUID(t), cronHTTPUID(t)
	resp, raw := f.put(t, id, "")
	require.Equal(t, 200, resp.StatusCode, string(raw))
	path := fmt.Sprintf("/api/v1/projects/%d/cron/jobs/%s/reservation", f.sp.ID, id)
	key := "request:" + run
	body := map[string]string{"actor": "worker", "run_uid": run, "occurrence_key": key}
	resp, raw = envDoRaw(t, f.target, "GET", path+"?occurrence_key="+key, nil, nil)
	require.Equal(t, 404, resp.StatusCode, string(raw))
	require.Contains(t, string(raw), "cron_reservation_absent")
	missing := fmt.Sprintf("/api/v1/projects/%d/cron/jobs/%s/reservation", f.sp.ID, cronHTTPUID(t))
	resp, raw = envDoRaw(t, f.target, "GET", missing+"?occurrence_key="+key, nil, nil)
	require.Equal(t, 503, resp.StatusCode, string(raw))
	resp, raw = envDoRaw(t, f.target, "PUT", missing, body, nil)
	require.Equal(t, 503, resp.StatusCode, string(raw))
	upstream, err := url.Parse(f.hub.URL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(upstream)
	route := func(endpoint string) {
		setClaimBindingHubURL(t, f.spoke, f.sp.ID, endpoint)
		c := f.credential
		c.HubURL = endpoint
		require.NoError(t, config.WriteFederationCredential(f.sp.UID, c))
	}
	old := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(old.Close)

	lost := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxy.ServeHTTP(httptest.NewRecorder(), r)
		w.WriteHeader(502)
	}))
	t.Cleanup(lost.Close)
	pending := func() {
		t.Helper()
		resp, raw = envDoRaw(t, f.target, "PUT", path, body, nil)
		require.Equal(t, 503, resp.StatusCode, string(raw))
		require.Contains(t, string(raw), "cron_reservation_pending")
	}
	route(old.URL)
	pending()
	old.Close()
	pending()
	route(lost.URL)
	pending()
	route(f.credential.HubURL)
	resp, raw = envDoRaw(t, f.target, "GET", path+"?occurrence_key="+key, nil, nil)
	require.Equal(t, 200, resp.StatusCode, string(raw))
	require.Contains(t, string(raw), run)
	resp, raw = envDoRaw(t, f.target, "PUT", path, body, nil)
	require.Equal(t, 200, resp.StatusCode, string(raw))
	require.Contains(t, string(raw), `"replayed":true`)
	var n int
	require.NoError(t, f.spoke.DB.QueryRowContext(t.Context(), "SELECT count(*) FROM meta WHERE key=$1", "cron_reservation."+id+"."+key).Scan(&n))
	require.Zero(t, n)
}

func TestCronReservationRelay(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	hub := newBridgeHubFixture(t)
	root := hub.root.private
	job, _, err := hub.store.PutCronJob(t.Context(), db.PutCronJob{ProjectID: root.ID, Actor: "member", Name: "Review", Definition: cronHTTPDefinition(t)})
	require.NoError(t, err)
	store := openReplicaServiceStore(t)
	token, _, err := store.CreateAPIToken(t.Context(), db.CreateAPITokenParams{Actor: "local-member", AdminActor: "admin", PlaintextToken: "local-member-test-token"})
	require.NoError(t, err)
	server := daemon.NewServer(forwardingTestConfig(daemon.ServerConfig{DB: store, Auth: config.AuthConfig{Token: "local-owner-test-token", RequireTokenIdentity: true}, FederationCredentials: config.DefaultFederationCredentialStore(), FederationCatalog: hub.catalog(hub.root.server.URL)}))
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	endpoint := httptest.NewServer(server.Handler())
	t.Cleanup(endpoint.Close)
	local := projectAccessFixture{store: store, server: endpoint}
	connect := bridgeConnectBody(root.Name, false)
	connect["serve_downstream"] = true
	code, _, raw := local.request(t, "POST", "/api/v1/federation/bridges", "", connect, bridgeOwnerHeaders)
	require.Equal(t, 200, code, string(raw))
	p, err := store.ProjectByUID(t.Context(), root.UID)
	require.NoError(t, err)
	grant, err := store.CreateRelayEnrollment(t.Context(), db.CreateRelayEnrollmentParams{ProjectID: p.ID, ParentTokenID: token.ID, SpokeInstanceUID: cronHTTPUID(t), ProtocolVersion: 1, Token: "leaf-test-token"})
	require.NoError(t, err)
	path := fmt.Sprintf("/api/v1/projects/%d/cron/jobs/%s/reservation", p.ID, job.UID)
	run := cronHTTPUID(t)
	code, _, raw = local.request(t, "PUT", path, "", map[string]string{"actor": "local-member", "run_uid": run, "occurrence_key": "request:" + run}, bearer(grant.Token))
	require.Equal(t, 200, code, string(raw))
	require.Contains(t, string(raw), run)
	got, err := hub.store.CronReservation(t.Context(), db.CronReservationParams{ProjectID: root.ID, JobUID: job.UID, OccurrenceKey: "request:" + run})
	require.NoError(t, err)
	require.Equal(t, "member", got.Winner.Actor)
	code, _, raw = local.request(t, "GET", path+"?occurrence_key=request:"+run, "", nil, bearer(grant.Token))
	require.Equal(t, 200, code, string(raw))
	require.Contains(t, string(raw), run)
}

func TestCronReservationReadAccess(t *testing.T) {
	for _, token := range []string{"reader-token", "bootstrap", "insecure"} {
		t.Run(token, func(t *testing.T) {
			opts := []testenv.Option{testenv.WithAuthToken("bootstrap"), testenv.WithRequireTokenIdentity()}
			headers := map[string]string{"Authorization": "Bearer " + token}
			want := http.StatusForbidden
			if token == "insecure" {
				opts = []testenv.Option{testenv.WithInsecureReadonly()}
				headers = nil
				want = http.StatusUnauthorized
			}
			env := testenv.New(t, opts...)
			p := seedProject(t, env, "cron-read")
			_, _, err := env.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{PlaintextToken: "reader-token", Actor: "viewer", AdminActor: db.BootstrapActor, Access: db.APITokenAccessRead})
			require.NoError(t, err)
			job, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: p.ID, Name: "Daily", Actor: "worker", Definition: cronHTTPDefinition(t)})
			require.NoError(t, err)
			path := fmt.Sprintf("/api/v1/projects/%d/cron/jobs/%s/reservation", p.ID, job.UID)
			key, run := "request:"+cronHTTPUID(t), cronHTTPUID(t)
			_, err = env.DB.ReserveCronOccurrence(t.Context(), db.CronReservationParams{ProjectID: p.ID, JobUID: job.UID, OccurrenceKey: key, RunUID: run, Actor: "worker"})
			require.NoError(t, err)
			resp, raw := envDoRaw(t, env, "PUT", path, map[string]string{"actor": "viewer", "run_uid": run, "occurrence_key": key}, headers)
			require.Equal(t, want, resp.StatusCode, string(raw))
			resp, raw = envDoRaw(t, env, "GET", path+"?occurrence_key="+key, nil, headers)
			require.Equal(t, 200, resp.StatusCode, string(raw))
			require.Contains(t, string(raw), run)
		})
	}
}

func TestCronReservationObserveAccess(t *testing.T) {
	f := newCronForwardFixture(t, func(_ *cronForwardFixture, cfg *daemon.ServerConfig) {
		cfg.HostAccess = allowAllHostAccess{}
	})
	_, _, err := f.spoke.DB.SetCronAccessPolicy(t.Context(), db.ProjectCronAccessPolicy{
		ProjectUID: f.sp.UID,
		Define:     db.CronGrant{Mode: "any"},
		Observe:    db.CronGrant{Mode: "teams", TeamUIDs: []string{}},
	}, "owner")
	require.NoError(t, err)
	path := fmt.Sprintf("/api/v1/projects/%d/cron/jobs/%s/reservation", f.sp.ID, cronHTTPUID(t))
	run := cronHTTPUID(t)
	key := "request:" + run
	resp, raw := envDoRaw(t, f.target, "GET", path+"?occurrence_key="+key, nil, nil)
	require.Equal(t, 403, resp.StatusCode, string(raw))
	require.Contains(t, string(raw), "cron_permission_denied")
	body := map[string]string{"actor": "tester", "run_uid": run, "occurrence_key": key}
	resp, raw = envDoRaw(t, f.target, "PUT", path, body, nil)
	require.Equal(t, 403, resp.StatusCode, string(raw))
	require.Contains(t, string(raw), "cron_permission_denied")
}

func TestCronReservationInvalidKey(t *testing.T) {
	f := newCronForwardFixture(t, nil)
	for env, project := range map[*testenv.Env]db.Project{f.target: f.sp, f.hub: f.hp} {
		path := fmt.Sprintf("/api/v1/projects/%d/cron/jobs/%s/reservation?occurrence_key=today", project.ID, cronHTTPUID(t))
		resp, raw := envDoRaw(t, env, "GET", path, nil, nil)
		require.Equal(t, 400, resp.StatusCode, string(raw))
		for _, part := range []string{"invalid occurrence key", "RFC3339", "request:", "uppercase ULID"} {
			assert.Contains(t, string(raw), part)
		}
	}
}
