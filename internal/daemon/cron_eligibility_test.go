package daemon_test

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/pkg/client/generated"
)

func eligibilityHTTP(t *testing.T, env *testenv.Env, method, path string, body any, status int) map[string]any {
	t.Helper()
	return eligibilityRequest(t, env, method, path, body, status, nil)
}

func eligibilityRequest(t *testing.T, env *testenv.Env, method, path string, body any, status int, headers map[string]string) map[string]any {
	t.Helper()
	res, raw := envDoRaw(t, env, method, path, body, headers)
	require.Equalf(t, status, res.StatusCode, "%s", raw)
	if status == 200 {
		var response interface{ Validate() error }
		switch {
		case strings.HasSuffix(path, "/candidates"):
			response = &generated.CronCandidates{}
		case strings.HasSuffix(path, "/grant"):
			response = &generated.RuntimeGrantInfo{}
		case strings.HasSuffix(path, "/confirmation"):
			response = &generated.RuntimeAcknowledgement{}
		}
		if response != nil {
			require.NoError(t, json.Unmarshal(raw, response))
			require.NoError(t, response.Validate())
		}
	}
	var out map[string]any
	require.NoError(t, json.Unmarshal(raw, &out))
	return out
}

func eligibilityJob(t *testing.T, env *testenv.Env, p db.Project) db.CronJob {
	t.Helper()
	d := cronHTTPDefinition(t)
	d.Options = []byte(`{"adapter":"example"}`)
	j, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: p.ID, Name: "Nightly", Actor: "tester", Definition: d})
	require.NoError(t, err)
	return j
}

func confirmation(g map[string]any, j db.CronJob) map[string]any {
	return map[string]any{"epoch": g["epoch"], "generation": g["generation"], "sequence": 1, "active": true, "adapter": "example", "interval_seconds": 10, "selections": []any{map[string]any{"job_uid": j.UID, "definition_event_uid": j.DefinitionEventUID}}}
}

func TestCronEligibilityObservationIsNotSelection(t *testing.T) {
	now := time.Now()
	env := testenv.New(t, func(c *daemon.ServerConfig) {
		c.CronRuntimes = daemon.NewCronRuntimeRegistry(now, func() time.Time { return now })
	})
	p := seedProject(t, env, "example-project")
	j := eligibilityJob(t, env, p)
	base := fmt.Sprintf("/api/v1/projects/%d/cron/", p.ID)
	a, b := cronHTTPUID(t), cronHTTPUID(t)
	path := base + "runtimes/" + a
	candidates := base + "jobs/" + j.UID + "/candidates"
	eligibilityHTTP(t, env, "PUT", base+"runtimes/"+b, runtimeHTTPBody(), 200)
	grant := eligibilityHTTP(t, env, "PUT", path+"/grant", ownerGrant(), 200)
	report := confirmation(grant, j)
	ack := eligibilityHTTP(t, env, "PUT", path+"/confirmation", report, 200)
	require.Equal(t, grant["generation"], ack["generation"])
	result := eligibilityHTTP(t, env, "GET", candidates, nil, 200)
	require.Equal(t, "unknown", result["coverage"])
	require.Len(t, result["candidates"], 1)
	require.Equal(t, a, result["candidates"].([]any)[0].(map[string]any)["runtime_uid"])
	now = now.Add(30 * time.Second)
	require.Equal(t, ack, eligibilityHTTP(t, env, "PUT", path+"/confirmation", report, 200))
	result = eligibilityHTTP(t, env, "GET", candidates, nil, 200)
	require.Equal(t, "unknown", result["coverage"])
	require.Equal(t, []any{}, result["candidates"])
	require.Equal(t, "live", eligibilityHTTP(t, env, "GET", base+"runtimes", nil, 200)["runtimes"].([]any)[0].(map[string]any)["status"])
}

func eligibilityPaths(p db.Project, runtime, job string) (string, string) {
	base := fmt.Sprintf("/api/v1/projects/%d/cron", p.ID)
	return base + "/runtimes/" + runtime, base + "/jobs/" + job + "/candidates"
}

func ownerGrant() map[string]any {
	return map[string]any{"reporter": "owner", "execution_actor": "tester", "adapter": "example"}
}

func TestCronEligibilityOrderAndRevocation(t *testing.T) {
	env := testenv.New(t)
	p := seedProject(t, env, "example-project")
	j := eligibilityJob(t, env, p)
	id := cronHTTPUID(t)
	path, read := eligibilityPaths(p, id, j.UID)
	other, otherRead := eligibilityPaths(seedProject(t, env, "other-project"), id, j.UID)
	g := eligibilityHTTP(t, env, "PUT", path+"/grant", ownerGrant(), 200)
	require.Equal(t, g, eligibilityHTTP(t, env, "GET", path+"/grant", nil, 200))
	report := confirmation(g, j)
	eligibilityHTTP(t, env, "PUT", other+"/confirmation", report, 403)
	eligibilityHTTP(t, env, "PUT", path+"/confirmation", report, 200)
	eligibilityHTTP(t, env, "GET", otherRead, nil, 404)
	missing := j
	missing.UID = cronHTTPUID(t)
	missingReport := confirmation(g, missing)
	missingReport["sequence"] = 2
	eligibilityHTTP(t, env, "PUT", path+"/confirmation", missingReport, 404)
	report["interval_seconds"] = 20
	eligibilityHTTP(t, env, "PUT", path+"/confirmation", report, 409)
	stop := confirmation(g, j)
	stop["sequence"], stop["active"], stop["selections"] = 2, false, []any{}
	ack := eligibilityHTTP(t, env, "PUT", path+"/confirmation", stop, 200)
	require.Equal(t, ack["confirmed_at"], ack["expires_at"])
	require.Equal(t, ack, eligibilityHTTP(t, env, "PUT", path+"/confirmation", stop, 200))
	eligibilityHTTP(t, env, "PUT", path+"/confirmation", report, 409)
	require.Empty(t, eligibilityHTTP(t, env, "GET", read, nil, 200)["candidates"])
	report["sequence"] = 3
	eligibilityHTTP(t, env, "PUT", path+"/confirmation", report, 200)
	require.Len(t, eligibilityHTTP(t, env, "GET", read, nil, 200)["candidates"], 1)
	res, raw := envDoRaw(t, env, "DELETE", path+"/grant", nil, nil)
	require.Equalf(t, 204, res.StatusCode, "%s", raw)
	eligibilityHTTP(t, env, "PUT", path+"/confirmation", report, 403)
	require.Empty(t, eligibilityHTTP(t, env, "GET", read, nil, 200)["candidates"])
	next := eligibilityHTTP(t, env, "PUT", path+"/grant", ownerGrant(), 200)
	require.NotEqual(t, g["generation"], next["generation"])
	eligibilityHTTP(t, env, "PUT", path+"/confirmation", report, 409)
	restarted := testenv.NewFromDB(t, filepath.Join(env.Home, "kata.db"))
	eligibilityHTTP(t, restarted, "GET", path+"/grant", nil, 403)
	fresh := eligibilityHTTP(t, restarted, "PUT", path+"/grant", ownerGrant(), 200)
	require.NotEqual(t, next["epoch"], fresh["epoch"])
	report["generation"] = fresh["generation"]
	eligibilityHTTP(t, restarted, "PUT", path+"/confirmation", report, 409)
}

func eligibilityWorkflow(t *testing.T, store db.Storage, p db.Project, author string) (db.CronJob, db.CronWorkflow) {
	t.Helper()
	def := cron.WorkflowDefinition{Version: 1, Steps: []cron.WorkflowStep{{Key: "inspect", Kind: "command", Command: "true"}}}
	w, _, err := store.PutCronWorkflow(t.Context(), db.PutCronWorkflow{ProjectID: p.ID, Name: "Inspect", Actor: author, Definition: def})
	require.NoError(t, err)
	d := cronHTTPDefinition(t)
	d.Action.Prompt = ""
	d.Action.WorkflowUID = w.UID
	j, _, err := store.PutCronJob(t.Context(), db.PutCronJob{ProjectID: p.ID, Name: "Nightly", Actor: "tester", Definition: d})
	require.NoError(t, err)
	return j, w
}

func TestCronEligibilityDefinitions(t *testing.T) {
	env := testenv.New(t)
	p := seedProject(t, env, "example-project")
	j, w := eligibilityWorkflow(t, env.DB, p, "tester")
	path, read := eligibilityPaths(p, cronHTTPUID(t), j.UID)
	g := eligibilityHTTP(t, env, "PUT", path+"/grant", ownerGrant(), 200)
	report := confirmation(g, j)
	eligibilityHTTP(t, env, "PUT", path+"/confirmation", report, 409)
	s := report["selections"].([]any)[0].(map[string]any)
	s["workflow_uid"], s["workflow_definition_event_uid"] = w.UID, w.DefinitionEventUID
	eligibilityHTTP(t, env, "PUT", path+"/confirmation", report, 200)
	result := eligibilityHTTP(t, env, "GET", read, nil, 200)
	require.Len(t, result["candidates"], 1)
	require.Equal(t, j.DefinitionEventUID, result["definition_event_uid"])
	require.Equal(t, w.DefinitionEventUID, result["workflow_definition_event_uid"])
	def := w.Definition
	def.Steps[0].Command = "echo changed"
	updated, _, err := env.DB.PutCronWorkflow(t.Context(), db.PutCronWorkflow{ProjectID: p.ID, Name: w.Name, Actor: "tester", Definition: def, UID: w.UID, ExpectedEventUID: w.DefinitionEventUID})
	require.NoError(t, err)
	require.Empty(t, eligibilityHTTP(t, env, "GET", read, nil, 200)["candidates"])
	report["sequence"] = 2
	eligibilityHTTP(t, env, "PUT", path+"/confirmation", report, 409)
	s["workflow_definition_event_uid"] = updated.DefinitionEventUID
	eligibilityHTTP(t, env, "PUT", path+"/confirmation", report, 200)
	d := j.Definition
	d.Options = []byte(`{"adapter":"different"}`)
	changed, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: p.ID, Name: j.Name, Actor: "tester", Definition: d, UID: j.UID, ExpectedEventUID: j.DefinitionEventUID})
	require.NoError(t, err)
	require.Empty(t, eligibilityHTTP(t, env, "GET", read, nil, 200)["candidates"])
	report["sequence"] = 3
	eligibilityHTTP(t, env, "PUT", path+"/confirmation", report, 409)
	s["definition_event_uid"] = changed.DefinitionEventUID
	eligibilityHTTP(t, env, "PUT", path+"/confirmation", report, 409)
}

func TestCronEligibilityDirectSpoke(t *testing.T) {
	for _, mode := range []string{"all", "none"} {
		t.Run(mode, func(t *testing.T) {
			f := newCronForwardFixture(t, func(_ *cronForwardFixture, cfg *daemon.ServerConfig) { cfg.CronExecution.ReplicaExecute = mode })
			j := eligibilityJob(t, f.hub, f.hp)
			_, missing := eligibilityPaths(f.sp, cronHTTPUID(t), cronHTTPUID(t))
			eligibilityHTTP(t, f.target, "GET", missing, nil, 404)
			b, err := f.spoke.DB.FederationBindingByProject(t.Context(), f.sp.ID)
			require.NoError(t, err)
			require.NoError(t, federation.SyncFederationOnce(t.Context(), f.spoke.DB, b, f.credential))
			id := cronHTTPUID(t)
			root, read := eligibilityPaths(f.hp, id, j.UID)
			path, remote := eligibilityPaths(f.sp, id, j.UID)
			grant := ownerGrant()
			grant["reporter"], grant["reporter_id"] = "enrollment", f.enrollmentID
			g := eligibilityHTTP(t, f.hub, "PUT", root+"/grant", grant, 200)
			eligibilityHTTP(t, f.hub, "GET", root+"/grant", nil, 403)
			require.Equal(t, g, eligibilityHTTP(t, f.target, "GET", path+"/grant", nil, 200))
			report := confirmation(g, j)
			eligibilityHTTP(t, f.target, "PUT", path, runtimeHTTPBody(), 200)
			require.Empty(t, eligibilityHTTP(t, f.hub, "GET", fmt.Sprintf("/api/v1/projects/%d/cron/runtimes", f.hp.ID), nil, 200)["runtimes"])
			if mode == "none" {
				eligibilityHTTP(t, f.target, "PUT", path+"/confirmation", report, 403)
				require.Empty(t, eligibilityHTTP(t, f.hub, "GET", read, nil, 200)["candidates"])
				return
			}
			ack := eligibilityHTTP(t, f.target, "PUT", path+"/confirmation", report, 200)
			result := eligibilityHTTP(t, f.hub, "GET", read, nil, 200)
			require.Equal(t, []any{ack}, result["candidates"])
			require.Equal(t, result, eligibilityHTTP(t, f.target, "GET", remote, nil, 200))
			report["active"], report["sequence"], report["selections"] = false, 2, []any{}
			eligibilityHTTP(t, f.target, "PUT", path+"/confirmation", report, 200)
			require.Empty(t, eligibilityHTTP(t, f.hub, "GET", read, nil, 200)["candidates"])
			report = confirmation(g, j)
			report["sequence"] = 3
			ack = eligibilityHTTP(t, f.target, "PUT", path+"/confirmation", report, 200)
			d := cronHTTPDefinition(t)
			d.Action.Prompt = "Edited"
			changed, _, err := f.hub.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: f.hp.ID, UID: j.UID, Name: j.Name, Actor: "tester", Definition: d, ExpectedEventUID: j.DefinitionEventUID})
			require.NoError(t, err)
			require.NoError(t, federation.SyncFederationOnce(t.Context(), f.spoke.DB, b, f.credential))
			require.Equal(t, ack, eligibilityHTTP(t, f.target, "PUT", path+"/confirmation", report, 200))
			report = confirmation(g, changed)
			report["sequence"] = 4
			eligibilityHTTP(t, f.target, "PUT", path+"/confirmation", report, 200)
			require.Len(t, eligibilityHTTP(t, f.hub, "GET", read, nil, 200)["candidates"], 1)
			require.NoError(t, f.hub.DB.RevokeFederationEnrollment(t.Context(), f.enrollmentID))
			require.Empty(t, eligibilityHTTP(t, f.hub, "GET", read, nil, 200)["candidates"])
			eligibilityHTTP(t, f.target, "PUT", path+"/confirmation", report, 403)
		})
	}
}

func TestCronEligibilityReporterToken(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("admin"), testenv.WithRequireTokenIdentity())
	p := seedProject(t, env, "example-project")
	j := eligibilityJob(t, env, p)
	path, read := eligibilityPaths(p, cronHTTPUID(t), j.UID)
	token, _, err := env.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{Actor: "reporter", PlaintextToken: "reporter-token", AdminActor: db.BootstrapActor})
	require.NoError(t, err)
	_, _, err = env.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{Actor: "reporter", PlaintextToken: "other-token", AdminActor: db.BootstrapActor})
	require.NoError(t, err)
	send := func(auth, method, path string, body any, status int) map[string]any {
		t.Helper()
		return eligibilityRequest(t, env, method, path, body, status, map[string]string{"Authorization": "Bearer " + auth})
	}
	grant := ownerGrant()
	grant["reporter"], grant["reporter_id"] = "db_token", token.ID
	send("reporter-token", "PUT", path+"/grant", grant, 404)
	g := send("admin", "PUT", path+"/grant", grant, 200)
	report := confirmation(g, j)
	send("other-token", "PUT", path+"/confirmation", report, 403)
	send("reporter-token", "PUT", path+"/confirmation", report, 200)
	require.Len(t, send("other-token", "GET", read, nil, 200)["candidates"], 1)
	require.Len(t, send("admin", "GET", read, nil, 200)["candidates"], 1)
	_, _, err = env.DB.RevokeAPIToken(t.Context(), token.ID, db.BootstrapActor)
	require.NoError(t, err)
	require.Empty(t, send("other-token", "GET", read, nil, 200)["candidates"])
}

func TestCronEligibilityLiveAccess(t *testing.T) {
	env := testenv.New(t)
	p := seedProject(t, env, "example-project")
	j := eligibilityJob(t, env, p)
	path, read := eligibilityPaths(p, cronHTTPUID(t), j.UID)
	g := eligibilityHTTP(t, env, "PUT", path+"/grant", ownerGrant(), 200)
	report := confirmation(g, j)
	res, _ := envDoRaw(t, env, "PUT", path+"/confirmation", report, map[string]string{"X-Forwarded-For": "192.0.2.2"})
	require.Equal(t, 403, res.StatusCode)
	eligibilityHTTP(t, env, "PUT", path+"/confirmation", report, 200)
	other := testenv.NewFromDB(t, filepath.Join(env.Home, "kata.db"))
	_, _, err := other.DB.SetProjectAccessPolicy(t.Context(), db.ProjectAccessPolicy{ProjectUID: p.UID, Visibility: "teams"}, "admin")
	require.NoError(t, err)
	require.Empty(t, eligibilityHTTP(t, env, "GET", read, nil, 200)["candidates"])
	report["sequence"] = 2
	eligibilityHTTP(t, env, "PUT", path+"/confirmation", report, 403)
	_, _, err = other.DB.SetProjectAccessPolicy(t.Context(), db.ProjectAccessPolicy{ProjectUID: p.UID, Visibility: "all"}, "admin")
	require.NoError(t, err)
	require.Empty(t, eligibilityHTTP(t, env, "GET", read, nil, 200)["candidates"])
	eligibilityHTTP(t, env, "PUT", path+"/confirmation", confirmation(g, j), 409)
	eligibilityHTTP(t, env, "PUT", path+"/confirmation", report, 200)
	require.Len(t, eligibilityHTTP(t, env, "GET", read, nil, 200)["candidates"], 1)
}

func TestCronEligibilityForwardFailures(t *testing.T) {
	for _, kind := range []string{"disabled", "push-disabled", "relay", "offline", "redirect", "unsupported", "rebind", "timeout", "wrong-scope", "wrong-origin", "empty-ack"} {
		t.Run(kind, func(t *testing.T) {
			var sent atomic.Int32
			jobID := cronHTTPUID(t)
			f := newCronForwardFixture(t, func(f *cronForwardFixture, cfg *daemon.ServerConfig) {
				b, err := f.spoke.DB.FederationBindingByProject(t.Context(), f.sp.ID)
				require.NoError(t, err)
				credential := f.credential
				switch kind {
				case "disabled":
					b.Enabled = false
				case "push-disabled":
					b.PushEnabled = false
				case "relay":
					configureClaimRelayBinding(t, f.spoke.DB, f.sp, f.hub.DB.InstanceUID(), "tester", "tester")
					return
				case "offline":
					cfg.FederationHubClient = nil
				case "wrong-scope":
					credential.Capabilities = "pull"
				case "wrong-origin":
					credential.HubURL = "https://other.example"
				default:
					endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if !strings.HasSuffix(r.URL.Path, "/federation/metadata") {
							sent.Add(1)
							if strings.HasSuffix(r.URL.Path, "/candidates") {
								_, _ = fmt.Fprintf(w, `{"project_uid":%q,"job_uid":%q,"coverage":"unknown","candidates":[]}`, f.hp.UID, jobID)
								return
							}
							_, _ = w.Write([]byte("{}"))
							return
						}
						switch kind {
						case "redirect":
							http.Redirect(w, r, "/other", http.StatusTemporaryRedirect)
							return
						case "timeout":
							<-r.Context().Done()
							return
						case "rebind":
							changed := b
							changed.HubURL = "https://other.example"
							if _, err := f.spoke.DB.UpsertFederationBinding(r.Context(), changed); err != nil {
								t.Error(err)
							}
						}
						_, _ = fmt.Fprintf(w, `{"project_id":%d,"project_uid":%q,"cron_runtime_confirmations":%t}`, f.hp.ID, f.hp.UID, kind != "unsupported")
					}))
					t.Cleanup(endpoint.Close)
					b.HubURL, credential.HubURL = endpoint.URL, endpoint.URL
				}
				_, err = f.spoke.DB.UpsertFederationBinding(t.Context(), b)
				require.NoError(t, err)
				require.NoError(t, config.WriteFederationCredential(f.sp.UID, credential))
			})
			path, read := eligibilityPaths(f.sp, cronHTTPUID(t), jobID)
			status := 503
			if kind == "unsupported" {
				status = 409
			}
			stop := map[string]any{"epoch": cronHTTPUID(t), "generation": cronHTTPUID(t), "adapter": "example", "active": false, "interval_seconds": 10, "sequence": 1, "selections": []any{}}
			eligibilityHTTP(t, f.target, "PUT", path+"/confirmation", stop, status)
			if kind == "empty-ack" {
				require.Equal(t, int32(1), sent.Load())
			} else {
				require.Zero(t, sent.Load())
			}
			if kind == "offline" || kind == "relay" || kind == "empty-ack" {
				eligibilityHTTP(t, f.target, "GET", read, nil, 503)
			}
		})
	}
}

func TestCronEligibilitySpokeReaderCannotReport(t *testing.T) {
	f := newCronForwardFixture(t, func(_ *cronForwardFixture, cfg *daemon.ServerConfig) {
		cfg.Auth = config.AuthConfig{Token: "admin", RequireTokenIdentity: true}
	})
	j := eligibilityJob(t, f.hub, f.hp)
	id := cronHTTPUID(t)
	root, _ := eligibilityPaths(f.hp, id, j.UID)
	path, read := eligibilityPaths(f.sp, id, j.UID)
	grant := ownerGrant()
	grant["reporter"], grant["reporter_id"] = "enrollment", f.enrollmentID
	g := eligibilityHTTP(t, f.hub, "PUT", root+"/grant", grant, 200)
	_, _, err := f.spoke.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{Actor: "reader", PlaintextToken: "reader-token", AdminActor: db.BootstrapActor})
	require.NoError(t, err)
	headers := map[string]string{"Authorization": "Bearer reader-token"}
	res, raw := envDoRaw(t, f.target, "GET", read, nil, headers)
	require.Equalf(t, 200, res.StatusCode, "%s", raw)
	res, raw = envDoRaw(t, f.target, "GET", path+"/grant", nil, headers)
	require.Equalf(t, 403, res.StatusCode, "%s", raw)
	stop := confirmation(g, j)
	stop["active"], stop["selections"] = false, []any{}
	res, raw = envDoRaw(t, f.target, "PUT", path+"/confirmation", stop, headers)
	require.Equalf(t, 403, res.StatusCode, "%s", raw)
	_, _, err = f.spoke.DB.SetProjectAccessPolicy(t.Context(), db.ProjectAccessPolicy{ProjectUID: f.sp.UID, Visibility: "teams"}, "admin")
	require.NoError(t, err)
	res, raw = envDoRaw(t, f.target, "GET", read, nil, headers)
	require.Equalf(t, 404, res.StatusCode, "%s", raw)
}

func TestCronEligibilityOwnedWorkflow(t *testing.T) {
	f := newCronForwardFixture(t, func(_ *cronForwardFixture, cfg *daemon.ServerConfig) { cfg.CronExecution.ReplicaExecute = "owned" })
	j, w := eligibilityWorkflow(t, f.hub.DB, f.hp, "other-member")
	b, err := f.spoke.DB.FederationBindingByProject(t.Context(), f.sp.ID)
	require.NoError(t, err)
	require.NoError(t, federation.SyncFederationOnce(t.Context(), f.spoke.DB, b, f.credential))
	id := cronHTTPUID(t)
	root, read := eligibilityPaths(f.hp, id, j.UID)
	path, _ := eligibilityPaths(f.sp, id, j.UID)
	grant := ownerGrant()
	grant["reporter"], grant["reporter_id"] = "enrollment", f.enrollmentID
	g := eligibilityHTTP(t, f.hub, "PUT", root+"/grant", grant, 200)
	report := confirmation(g, j)
	s := report["selections"].([]any)[0].(map[string]any)
	s["workflow_uid"], s["workflow_definition_event_uid"] = w.UID, w.DefinitionEventUID
	refusal := eligibilityHTTP(t, f.target, "PUT", path+"/confirmation", report, 403)
	require.Contains(t, refusal["error"].(map[string]any)["message"], w.UID)
	require.Empty(t, eligibilityHTTP(t, f.hub, "GET", read, nil, 200)["candidates"])
}

func TestCronEligibilityProjectPause(t *testing.T) {
	env := testenv.New(t)
	p := seedProject(t, env, "example-project")
	j := eligibilityJob(t, env, p)
	path, read := eligibilityPaths(p, cronHTTPUID(t), j.UID)
	g := eligibilityHTTP(t, env, "PUT", path+"/grant", ownerGrant(), 200)
	eligibilityHTTP(t, env, "PUT", path+"/confirmation", confirmation(g, j), 200)
	setPause := func(paused bool) {
		_, err := env.DB.SetCronProjectPause(t.Context(), db.SetCronProjectPauseIn{ProjectID: p.ID, Actor: "tester", Paused: paused})
		require.NoError(t, err)
	}
	report := confirmation(g, j)
	for i, observe := range []string{"read", "retry", "refresh"} {
		setPause(true)
		switch observe {
		case "read":
			require.Empty(t, eligibilityHTTP(t, env, "GET", read, nil, 200)["candidates"])
		case "retry":
			eligibilityHTTP(t, env, "PUT", path+"/confirmation", report, 409)
		case "refresh":
			next := confirmation(g, j)
			next["sequence"] = i + 2
			eligibilityHTTP(t, env, "PUT", path+"/confirmation", next, 409)
		}
		setPause(false)
		require.Empty(t, eligibilityHTTP(t, env, "GET", read, nil, 200)["candidates"], observe)
		eligibilityHTTP(t, env, "PUT", path+"/confirmation", report, 409)
		report["sequence"] = i + 2
		eligibilityHTTP(t, env, "PUT", path+"/confirmation", report, 200)
		require.Len(t, eligibilityHTTP(t, env, "GET", read, nil, 200)["candidates"], 1)
	}
}

func TestCronEligibilityAdapterPreferences(t *testing.T) {
	env := testenv.New(t)
	p := seedProject(t, env, "example-project")
	path, _ := eligibilityPaths(p, cronHTTPUID(t), "")
	g := eligibilityHTTP(t, env, "PUT", path+"/grant", ownerGrant(), 200)
	j := eligibilityJob(t, env, p)
	report := confirmation(g, j)
	for i, options := range []string{`{"adapter":42}`, `{"adapter":"  "}`, `{"adapter":" example "}`} {
		d := cronHTTPDefinition(t)
		d.Options = []byte(options)
		job, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: p.ID, Name: fmt.Sprintf("Job %d", i), Actor: "tester", Definition: d})
		require.NoError(t, err)
		report["sequence"] = i + 1
		report["selections"] = append(report["selections"].([]any), confirmation(g, job)["selections"].([]any)[0])
		if i == 2 {
			eligibilityHTTP(t, env, "PUT", path+"/confirmation", report, 409)
			break
		}
		eligibilityHTTP(t, env, "PUT", path+"/confirmation", report, 200)
		_, read := eligibilityPaths(p, "", job.UID)
		require.Len(t, eligibilityHTTP(t, env, "GET", read, nil, 200)["candidates"], 1)
	}
}

func eligibilityServer(t *testing.T, store db.Storage) *testenv.Env {
	t.Helper()
	server := daemon.NewServer(daemon.ServerConfig{DB: store})
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	endpoint := httptest.NewServer(server.Handler())
	t.Cleanup(endpoint.Close)
	return &testenv.Env{URL: endpoint.URL, HTTP: endpoint.Client()}
}

func confirmedWorkflow(t *testing.T, store db.Storage, env *testenv.Env) (db.CronWorkflow, string, string, map[string]any) {
	t.Helper()
	p, err := store.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	j, w := eligibilityWorkflow(t, store, p, "tester")
	path, read := eligibilityPaths(p, cronHTTPUID(t), j.UID)
	g := eligibilityHTTP(t, env, "PUT", path+"/grant", ownerGrant(), 200)
	report := confirmation(g, j)
	s := report["selections"].([]any)[0].(map[string]any)
	s["workflow_uid"], s["workflow_definition_event_uid"] = w.UID, w.DefinitionEventUID
	eligibilityHTTP(t, env, "PUT", path+"/confirmation", report, 200)
	require.Len(t, eligibilityHTTP(t, env, "GET", read, nil, 200)["candidates"], 1)
	return w, path, read, report
}

func TestCronEligibilityWrongServerRevoke(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		first, second := eligibilityServer(t, store), eligibilityServer(t, store)
		_, path, read, report := confirmedWorkflow(t, store, first)
		eligibilityHTTP(t, second, "DELETE", path+"/grant", nil, 404)
		require.Len(t, eligibilityHTTP(t, first, "GET", read, nil, 200)["candidates"], 1)
		report["sequence"] = 2
		ack := eligibilityHTTP(t, first, "PUT", path+"/confirmation", report, 200)
		require.Equal(t, []any{ack}, eligibilityHTTP(t, first, "GET", read, nil, 200)["candidates"])
	})
}

func TestCronEligibilityHeldWorkflow(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		env := eligibilityServer(t, store)
		w, path, read, report := confirmedWorkflow(t, store, env)
		// Older daemons could retain the reserved argv step without an argument vector.
		q := store.(interface {
			ExecContext(context.Context, string, ...any) (sql.Result, error)
		})
		_, err := q.ExecContext(t.Context(), `UPDATE cron_workflows SET definition_json=$1 WHERE uid=$2`, `{"version":1,"steps":[{"key":"reserved","kind":"argv"}]}`, w.UID)
		require.NoError(t, err)
		report["sequence"] = 2
		eligibilityHTTP(t, env, "PUT", path+"/confirmation", report, 400)
		eligibilityHTTP(t, env, "GET", read, nil, 400)
	})
}

type futureJobStore struct{ db.Storage }

func (s futureJobStore) CronJob(ctx context.Context, project int64, id string) (db.CronJob, error) {
	j, err := s.Storage.CronJob(ctx, project, id)
	j.Definition.Version = 2
	return j, err
}

func TestCronEligibilityUnsupportedJob(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		p, err := store.CreateProject(t.Context(), "example-project")
		require.NoError(t, err)
		j, _ := eligibilityWorkflow(t, store, p, "tester")
		_, read := eligibilityPaths(p, cronHTTPUID(t), j.UID)
		eligibilityHTTP(t, eligibilityServer(t, futureJobStore{store}), "GET", read, nil, 400)
	})
}

func TestCronEligibilityCompleteSelection(t *testing.T) {
	f := newCronForwardFixture(t, func(_ *cronForwardFixture, cfg *daemon.ServerConfig) {
		cfg.CronExecution.ReplicaExecute = "all"
	})
	d := cronHTTPDefinition(t)
	d.Options = []byte(`{"adapter":"example"}`)
	selections := make([]cron.RuntimeSelection, 129)
	var job db.CronJob
	for i := range selections {
		j, _, err := f.hub.DB.PutCronJob(t.Context(), db.PutCronJob{
			ProjectID: f.hp.ID, Name: fmt.Sprintf("Job %d", i), Actor: "tester", Definition: d,
		})
		require.NoError(t, err)
		selections[i] = cron.RuntimeSelection{JobUID: j.UID, DefinitionEventUID: j.DefinitionEventUID}
		job = j
	}
	b, err := f.spoke.DB.FederationBindingByProject(t.Context(), f.sp.ID)
	require.NoError(t, err)
	require.NoError(t, federation.SyncFederationOnce(t.Context(), f.spoke.DB, b, f.credential))

	for _, route := range []string{"root", "spoke"} {
		t.Run(route, func(t *testing.T) {
			id := cronHTTPUID(t)
			root, read := eligibilityPaths(f.hp, id, job.UID)
			env, path, candidates := f.hub, root, read
			grant := ownerGrant()
			if route == "spoke" {
				env = f.target
				path, candidates = eligibilityPaths(f.sp, id, job.UID)
				grant["reporter"], grant["reporter_id"] = "enrollment", f.enrollmentID
			}
			g := eligibilityHTTP(t, f.hub, "PUT", root+"/grant", grant, 200)
			report := confirmation(g, job)
			report["selections"] = selections
			putConfirmation := func(report map[string]any, size, status int) []byte {
				t.Helper()
				raw, err := json.Marshal(report)
				require.NoError(t, err)
				require.LessOrEqual(t, len(raw), size)
				body := string(raw) + strings.Repeat(" ", size-len(raw))
				req, err := http.NewRequestWithContext(t.Context(), "PUT", env.URL+path+"/confirmation", strings.NewReader(body))
				require.NoError(t, err)
				req.Header.Set("Content-Type", "application/json")
				res, err := env.HTTP.Do(req) //nolint:gosec // test request to loopback URL
				require.NoError(t, err)
				data := readClose(t, res)
				require.Equalf(t, status, res.StatusCode, "%s", data)
				return data
			}
			const limit = 64 << 10
			data := putConfirmation(report, limit, 200)
			var ack map[string]any
			require.NoError(t, json.Unmarshal(data, &ack))
			require.Equal(t, []any{ack}, eligibilityHTTP(t, f.hub, "GET", read, nil, 200)["candidates"])

			next := confirmation(g, job)
			next["sequence"] = 2
			putConfirmation(next, limit+1, http.StatusRequestEntityTooLarge)
			require.Equal(t, ack, eligibilityHTTP(t, env, "PUT", path+"/confirmation", report, 200))
			require.Equal(t, []any{ack}, eligibilityHTTP(t, env, "GET", candidates, nil, 200)["candidates"])
			res, data := envDoRaw(t, f.hub, "DELETE", root+"/grant", nil, nil)
			require.Equal(t, 204, res.StatusCode, string(data))
		})
	}
}

func TestCronEligibilityConfirmationBounds(t *testing.T) {
	env := testenv.New(t)
	p := seedProject(t, env, "example-project")
	j := eligibilityJob(t, env, p)
	path, _ := eligibilityPaths(p, cronHTTPUID(t), j.UID)
	g := eligibilityHTTP(t, env, "PUT", path+"/grant", ownerGrant(), 200)
	for field, value := range map[string]any{"sequence": 0, "interval_seconds": 9} {
		report := confirmation(g, j)
		report[field] = value
		res, raw := envDoRaw(t, env, "PUT", path+"/confirmation", report, nil)
		require.Equalf(t, 400, res.StatusCode, "%s", raw)
		require.Contains(t, string(raw), field)
	}
}

func TestCronEligibilityExternalNotification(t *testing.T) {
	env, p, issue, d := nativeCronEnrollmentFixture(t)
	d.Issue = &cron.IssuePolicy{Kind: "existing", UID: issue.UID}
	j, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: p.ID, Name: "Notify", Actor: "tester", Definition: d})
	require.NoError(t, err)
	path, read := eligibilityPaths(p, cronHTTPUID(t), j.UID)
	g := eligibilityHTTP(t, env, "PUT", path+"/grant", ownerGrant(), 200)
	eligibilityHTTP(t, env, "PUT", path+"/confirmation", confirmation(g, j), 200)
	require.Len(t, eligibilityHTTP(t, env, "GET", read, nil, 200)["candidates"], 1)
}

func TestCronEligibilityReadonly(t *testing.T) {
	env := testenv.New(t, testenv.WithInsecureReadonly())
	p := seedProject(t, env, "example-project")
	j := eligibilityJob(t, env, p)
	_, read := eligibilityPaths(p, "", j.UID)
	eligibilityHTTP(t, env, "GET", read, nil, 200)
	_, _, err := env.DB.SetProjectAccessPolicy(t.Context(), db.ProjectAccessPolicy{ProjectUID: p.UID, Visibility: "teams"}, "admin")
	require.NoError(t, err)
	eligibilityHTTP(t, env, "GET", read, nil, 404)
}

func TestCronEligibilityReadonlySpoke(t *testing.T) {
	f := newCronForwardFixture(t, func(_ *cronForwardFixture, cfg *daemon.ServerConfig) { cfg.InsecureReadonly = true })
	j := eligibilityJob(t, f.hub, f.hp)
	path, _ := eligibilityPaths(f.hp, cronHTTPUID(t), j.UID)
	g := eligibilityHTTP(t, f.hub, "PUT", path+"/grant", ownerGrant(), 200)
	ack := eligibilityHTTP(t, f.hub, "PUT", path+"/confirmation", confirmation(g, j), 200)
	_, read := eligibilityPaths(f.sp, "", j.UID)
	result := eligibilityHTTP(t, f.target, "GET", read, nil, 200)
	require.Equal(t, []any{ack}, result["candidates"])
	require.Equal(t, j.DefinitionEventUID, result["definition_event_uid"])
	_, _, err := f.spoke.DB.SetProjectAccessPolicy(t.Context(), db.ProjectAccessPolicy{ProjectUID: f.sp.UID, Visibility: "teams"}, "admin")
	require.NoError(t, err)
	eligibilityHTTP(t, f.target, "GET", read, nil, 404)
}

func TestCronEligibilityObserveAccess(t *testing.T) {
	env := testenv.New(t)
	p := seedProject(t, env, "example-project")
	j := eligibilityJob(t, env, p)
	path, read := eligibilityPaths(p, cronHTTPUID(t), j.UID)
	g := eligibilityHTTP(t, env, "PUT", path+"/grant", ownerGrant(), 200)
	report := confirmation(g, j)
	eligibilityHTTP(t, env, "PUT", path+"/confirmation", report, 200)
	policy, err := env.DB.CronAccessPolicy(t.Context(), p.UID)
	require.NoError(t, err)
	policy.Observe = db.CronGrant{Mode: "teams", TeamUIDs: []string{}}
	_, _, err = env.DB.SetCronAccessPolicy(t.Context(), policy, "owner")
	require.NoError(t, err)
	report["sequence"] = 2
	eligibilityHTTP(t, env, "PUT", path+"/confirmation", report, 403)
	require.Empty(t, eligibilityHTTP(t, env, "GET", read, nil, 200)["candidates"])
}
