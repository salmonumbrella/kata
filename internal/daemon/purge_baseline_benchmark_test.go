package daemon_test

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/db/pgstore/pgstoretest"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/federation"
)

type purgeBenchmarkStore interface {
	db.Storage
	db.PurgeBaselineStore
}

func openPurgeBenchmarkStore(b *testing.B, backend string) purgeBenchmarkStore {
	b.Helper()
	ctx := b.Context()
	if backend == "postgres" {
		if testing.Short() {
			b.Skip("requires postgres testcontainer")
		}
		dsn, cleanup := pgstoretest.NewDatabase(b, ctx)
		b.Cleanup(cleanup)
		store, err := pgstore.Open(ctx, dsn)
		require.NoError(b, err)
		b.Cleanup(func() { require.NoError(b, store.Close()) })
		return store
	}
	store, err := sqlitestore.Open(ctx, filepath.Join(b.TempDir(), "purge.db"))
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, store.Close()) })
	return store
}

// BenchmarkPurgeBaseline measures the unsigned embedded HTTP handler and the
// worker pass separately. ns/op includes both. Starting the pass immediately
// after the response excludes scheduling delay and prevents overlapping work.
func BenchmarkPurgeBaseline(b *testing.B) {
	for _, backend := range []string{"sqlite", "postgres"} {
		for _, survivors := range []int{10, 100} {
			for _, mode := range []string{"synchronous", "deferred"} {
				b.Run(fmt.Sprintf("%s/survivors=%d/%s", backend, survivors, mode), func(b *testing.B) {
					benchmarkPurgeBaseline(b, openPurgeBenchmarkStore(b, backend), survivors, mode == "deferred")
				})
			}
		}
	}
}

func benchmarkPurgeBaseline(b *testing.B, store purgeBenchmarkStore, survivors int, deferred bool) {
	b.Helper()
	ctx := b.Context()
	project, err := store.CreateProject(ctx, "example-hub")
	require.NoError(b, err)
	create := func(title string) db.Issue {
		b.Helper()
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: title, Author: "worker"})
		require.NoError(b, err)
		return issue
	}
	want := make([]string, 0, survivors)
	for i := range survivors {
		want = append(want, create(fmt.Sprintf("remaining issue %d", i)).UID)
	}
	binding, err := store.EnableProjectFederation(ctx, project.ID, "worker")
	require.NoError(b, err)
	runner := &federation.Runner{DB: store, PurgeBaselines: store, Wake: federation.NewWakeQueue()}
	server := daemon.NewServer(daemon.ServerConfig{
		DB:                    store,
		StartedAt:             time.Now().UTC(),
		Broadcaster:           daemon.NewEventBroadcaster(),
		FederationWakeProject: runner.Wake.WakeProject,
		DeferPurgeBaseline:    func() bool { return deferred },
	})
	b.Cleanup(func() { require.NoError(b, server.Close()) })
	handler := server.Handler()
	local := context.WithValue(ctx, http.LocalAddrContextKey, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 7777})
	var responseTime, workerTime time.Duration
	b.ReportAllocs()
	for b.Loop() {
		b.StopTimer()
		victim := create("remove")
		path := fmt.Sprintf("/api/v1/projects/%d/issues/%s/actions/purge", project.ID, victim.UID)
		request := httptest.NewRequestWithContext(local, http.MethodPost, path, strings.NewReader(`{"actor":"worker"}`))
		request.RemoteAddr = "127.0.0.1:41000"
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("X-Kata-Confirm", "PURGE "+project.Name+"#"+victim.ShortID)
		recorder := httptest.NewRecorder()
		b.StartTimer()
		start := time.Now()
		handler.ServeHTTP(recorder, request)
		responseTime += time.Since(start)
		b.StopTimer()
		require.Equal(b, http.StatusOK, recorder.Code, recorder.Body.String())
		var result api.PurgeResponse
		require.NoError(b, json.Unmarshal(recorder.Body.Bytes(), &result.Body))
		reset := result.Body.PurgeLog.PurgeResetAfterEventID
		if reset == nil || *reset <= binding.ReplayHorizonEventID {
			b.Fatal("purge failed to advance the reset boundary")
		}
		if deferred {
			current, err := store.FederationBindingByProject(ctx, project.ID)
			require.NoError(b, err)
			require.Equal(b, binding.ReplayHorizonEventID, current.ReplayHorizonEventID)
			b.StartTimer()
			start = time.Now()
			err = runner.RunOnce(ctx)
			workerTime += time.Since(start)
			b.StopTimer()
			require.NoError(b, err)
		}
		binding, err = store.FederationBindingByProject(ctx, project.ID)
		require.NoError(b, err)
		require.Greater(b, binding.ReplayHorizonEventID, *reset)
		require.Equal(b, binding.ReplayHorizonEventID-1, binding.PullCursorEventID)
		page, err := store.ReadFederation(ctx, db.FederationReadParams{
			ProjectID: project.ID, AfterID: binding.PullCursorEventID, Features: db.SupportedEventFeatures, Limit: 500,
		})
		require.NoError(b, err)
		require.Zero(b, page.ResetAfterID)
		var got []string
		for _, event := range page.Events {
			if event.Type == "issue.snapshot" {
				got = append(got, db.EventIssueUID(event.IssueUID))
			}
		}
		require.ElementsMatch(b, want, got)
		b.StartTimer()
	}
	b.ReportMetric(float64(responseTime.Nanoseconds())/float64(b.N), "response-ns/op")
	b.ReportMetric(float64(workerTime.Nanoseconds())/float64(b.N), "worker-ns/op")
}
