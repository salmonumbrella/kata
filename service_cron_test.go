package kata

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore/pgstoretest"
)

func TestServiceCronExecutionConfig(t *testing.T) {
	for _, mode := range []string{"", "owned", "invalid", "project"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("KATA_HOME", t.TempDir())
			cfg := Config{DSN: filepath.Join(t.TempDir(), "db"), Auth: AuthConfig{TrustCallerAuthentication: true}, CronExecution: CronExecutionConfig{ReplicaExecute: mode}}
			if mode == "project" {
				cfg.CronExecution = CronExecutionConfig{ReplicaExecute: "none", Projects: []CronExecutionProjectConfig{{Name: "company-project", Execute: "all"}}}
			}
			service, err := New(t.Context(), cfg)
			if mode == "invalid" {
				require.ErrorContains(t, err, "cron.replica_execute")
				require.True(t, strings.HasPrefix(err.Error(), "kata:"), "%s", err)
				return
			}
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, service.Close()) })
			project, err := service.store.CreateProject(t.Context(), "company-project")
			require.NoError(t, err)
			_, err = service.store.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://daemon.example", HubProjectID: 42, HubProjectUID: project.UID, Actor: "company-member", Enabled: true, PushEnabled: true})
			require.NoError(t, err)
			recorder := httptest.NewRecorder()
			service.Handler().ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("/api/v1/projects/%d/cron/capabilities", project.ID), nil))
			require.Equalf(t, 200, recorder.Code, "%s", recorder.Body.String())
			var result struct {
				Execution struct {
					Mode string `json:"mode"`
				} `json:"execution"`
			}
			require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &result))
			want := mode
			if mode == "" {
				want = "none"
			}
			if mode == "project" {
				want = "all"
			}
			require.Equal(t, want, result.Execution.Mode)
		})
	}
}

func TestServiceCronReservationOwner(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			t.Setenv("KATA_HOME", t.TempDir())
			cfg := Config{DSN: filepath.Join(t.TempDir(), "service.db"), Auth: AuthConfig{Token: "service-token"}}
			if backend == "postgres" {
				dsn, cleanup := pgstoretest.NewDatabase(t, ctx)
				t.Cleanup(cleanup)
				cfg.DSN = dsn
			}
			service, err := New(ctx, cfg)
			require.NoError(t, err)
			instance := service.store.InstanceUID()
			spec := ProjectSpec{UID: "01HZNQ7VFPK1XGD8R5MABCD4EX", Name: "host-project"}
			result, err := service.EnsureProject(ctx, spec)
			require.NoError(t, err)
			p := result.Project
			job, _, err := service.store.PutCronJob(ctx, db.PutCronJob{ProjectID: p.ID, Actor: "worker", Name: "Review", Definition: cron.JobDefinition{Version: 1, Kind: "job", Enabled: true, Trigger: cron.Trigger{Kind: "manual"}, Action: cron.Action{Kind: "execute", Prompt: "Review"}, Issue: &cron.IssuePolicy{Kind: "per-run", Title: "Review"}, Overlap: "forbid", Catchup: "skip"}})
			require.NoError(t, err)
			path := fmt.Sprintf("/api/v1/projects/%d/cron/reservations/01HZNQ7VFPK1XGD8R5MABCD4EZ", p.ID)
			request := func(method string, status int) string {
				t.Helper()
				body := ""
				if method == http.MethodPut {
					body = fmt.Sprintf(`{"job_uid":%q,"definition_event_uid":%q,"actor":"  worker  ","occurrence_key":"2030-01-02T03:04:05Z"}`, job.UID, job.DefinitionEventUID)
				}
				req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Authorization", "Bearer service-token")
				response := httptest.NewRecorder()
				service.Handler().ServeHTTP(response, req)
				require.Equal(t, status, response.Code, response.Body.String())
				return response.Body.String()
			}
			request(http.MethodPut, 503)
			require.NoError(t, service.Close())
			for _, owner := range []string{"01HZNQ7VFPK1XGD8R5MABCD4EY", instance} {
				cfg.CronExecution.ReservationOwners = []CronReservationOwner{{ProjectUID: p.UID, InstanceUID: owner}}
				service, err = New(ctx, cfg)
				require.NoError(t, err)
				if owner != instance {
					request(http.MethodGet, 503)
					require.NoError(t, service.Close())
					continue
				}
				t.Cleanup(func() { require.NoError(t, service.Close()) })
				require.Contains(t, request(http.MethodPut, 200), `"replayed":false`)
				require.Contains(t, request(http.MethodPut, 200), `"replayed":true`)
				require.Contains(t, request(http.MethodGet, 200), `"actor":"worker"`)
			}
		})
	}
}
