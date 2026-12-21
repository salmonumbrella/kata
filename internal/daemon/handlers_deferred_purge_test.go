package daemon_test

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestDeferredPurgeLeavesMetadataBootstrapReadyBeforeWorker(t *testing.T) {
	ctx := t.Context()
	wake := make(chan int64, 1)
	env := testenv.New(t, func(cfg *daemon.ServerConfig) {
		cfg.DeferPurgeBaseline = func() bool { return true }
		cfg.FederationWakeProject = func(projectID int64) {
			select {
			case wake <- projectID:
			default:
			}
		}
	})
	project, err := env.DB.CreateProject(ctx, "example-hub")
	require.NoError(t, err)
	issue, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Author: "worker", Title: "remove"})
	require.NoError(t, err)
	before, err := env.DB.EnableProjectFederation(ctx, project.ID, "worker")
	require.NoError(t, err)
	path := fmt.Sprintf("/api/v1/projects/%d/issues/%s/actions/purge", project.ID, issue.UID)
	response, raw := envDoRaw(t, env, http.MethodPost, path, map[string]string{"actor": "worker"},
		map[string]string{"X-Kata-Confirm": "PURGE " + project.Name + "#" + issue.ShortID})
	require.Equal(t, http.StatusOK, response.StatusCode, string(raw))
	var result api.PurgeResponse
	require.NoError(t, json.Unmarshal(raw, &result.Body))
	require.NotNil(t, result.Body.PurgeLog.PurgeResetAfterEventID)
	select {
	case id := <-wake:
		require.Equal(t, project.ID, id)
	default:
		t.Fatal("purge did not wake the worker")
	}

	pending, err := env.DB.PendingPurgeBaselines(ctx)
	require.NoError(t, err)
	require.Equal(t, []int64{project.ID}, pending)
	current, err := env.DB.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	require.Equal(t, before.ReplayHorizonEventID, current.ReplayHorizonEventID)

	metadata, err := env.DB.ReadFederation(ctx, db.FederationReadParams{
		ProjectID: project.ID, Metadata: true, Features: db.SupportedEventFeatures,
	})
	require.NoError(t, err)
	require.Greater(t, metadata.Binding.ReplayHorizonEventID, *result.Body.PurgeLog.PurgeResetAfterEventID)
	require.NoError(t, env.DB.RefreshPendingPurgeBaseline(ctx, project.ID))
	current, err = env.DB.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	require.Equal(t, metadata.Binding.ReplayHorizonEventID, current.ReplayHorizonEventID)
	pending, err = env.DB.PendingPurgeBaselines(ctx)
	require.NoError(t, err)
	require.Empty(t, pending)
}
