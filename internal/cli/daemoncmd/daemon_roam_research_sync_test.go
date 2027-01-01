package daemoncmd

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/issuesync"
	"go.kenn.io/kata/internal/roamsync"
)

func TestDaemonRoamScheduledDelivery(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	t.Setenv("TEST_ROAM_TOKEN", "fake-token")
	desktop := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"success":true,"result":[["{{DONE}} Example",2]]}`)
	}))
	t.Cleanup(desktop.Close)
	pin := config.RoamResearchSyncConfig{Graph: "notes", Transport: "local", Endpoint: desktop.URL, TokenEnv: "TEST_ROAM_TOKEN"}
	target := roamsync.Destination(pin)
	raw, err := target.Encode()
	require.NoError(t, err)
	s := realdaemon.OpenKataTestDB(t, filepath.Join(t.TempDir(), "runtime.db"))
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	store := newRuntimeNotionRecordingStore(s, make(chan db.IssueSyncStatus, 1))
	p, err := s.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	b, err := s.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: p.ID, Provider: roamsync.Provider, SourceKey: target.SourceKey(), RemoteID: pin.Graph, DisplayName: pin.Graph, Config: raw, IntervalSeconds: 60})
	require.NoError(t, err)
	issue, _, err := s.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "Example", Author: "worker"})
	require.NoError(t, err)
	_, _, err = s.LinkIssueStatus(ctx, db.IssueStatusLinkParams{ProjectID: p.ID, ProjectUID: p.UID, IssueID: issue.ID, IssueUID: issue.UID, Actor: "worker", ExternalID: "example", StaleBefore: time.Now().Add(-time.Hour)})
	require.NoError(t, err)
	_, _, _, err = s.CloseIssue(ctx, issue.ID, "done", "worker", "Completed task", nil)
	require.NoError(t, err)
	workers := NewDaemonWorkerGroup()
	t.Cleanup(func() { cancel(); require.True(t, workers.Wait(context.WithoutCancel(t.Context()))) })
	startRoamResearchSyncRunner(ctx, workers, nil, store, pin, nil, issuesync.NewProgressTracker())
	finished := waitRuntimeNotionRecord(t, store.recorded)
	require.NotNil(t, finished.LastSuccessAt)
	pending, err := s.CountPendingIssueStatuses(ctx, b.ID)
	require.NoError(t, err)
	require.Zero(t, pending)
}
