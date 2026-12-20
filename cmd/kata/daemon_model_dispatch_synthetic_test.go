package main

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.kenn.io/kata/internal/agentsview"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/transcript"
)

type syntheticDispatchQueue struct {
	mu       sync.Mutex
	claim    *db.ModelLookupClaim
	finished chan struct{}
}

func TestModelGenerationRecoversBoundIdentityMismatch(t *testing.T) {
	var identities, posts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/version":
			_, _ = w.Write([]byte(`{"api_version":81}`))
		case "/api/v1/invocations/identity":
			if identities.Add(1) <= 2 {
				_, _ = w.Write([]byte(`{"archive_id":"archive","principal":"principal"}`))
			} else {
				_, _ = w.Write([]byte(`{"archive_id":"archive","principal":"other"}`))
			}
		case "/api/v1/invocations/model":
			posts.Add(1)
		}
	}))
	t.Cleanup(server.Close)
	svc, err := agentsview.NewService(config.ResolvedAgentsView{URL: server.URL, BrowserURL: server.URL, VerifyModels: true}, false)
	if err != nil {
		t.Fatal(err)
	}
	q := &identityTrackingQueue{syntheticDispatchQueue: &syntheticDispatchQueue{claim: &db.ModelLookupClaim{UID: "old", Token: "token", Request: `{"state":"pending","archive_id":"archive","principal":"principal","agent":"codex","session_id":"123e4567-e89b-12d3-a456-426614174000","written_at":"2026-01-01T00:00:00Z","attempts":0}`}, finished: make(chan struct{})}, claims: make(chan string, 16)}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var owner modelGenerationOwner
	t.Cleanup(func() { cancel(); owner.replace(t.Context(), nil) })
	startModelIdentityGenerationWithQueue(ctx, &owner, svc, q, daemon.NewEventBroadcaster(), log.New(io.Discard, "", 0), true)
	for {
		select {
		case principal := <-q.claims:
			if principal == "other" {
				if posts.Load() != 0 {
					t.Fatal("old invocation was posted across identities")
				}
				snapshot, ok := svc.IdentitySnapshot()
				if !ok || snapshot.Identity.Principal != "other" {
					t.Fatal("new identity not published")
				}
				return
			}
		case <-ctx.Done():
			t.Fatal("worker did not renew after bound identity mismatch")
		}
	}
}

type identityTrackingQueue struct {
	*syntheticDispatchQueue
	claims chan string
}

type expiryOrderingQueue struct {
	*syntheticDispatchQueue
	expired           atomic.Bool
	claimBeforeExpiry atomic.Bool
	claims            atomic.Int32
}

type retryExpiryQueue struct {
	*syntheticDispatchQueue
	attempts   atomic.Int32
	alwaysFail bool
}

func (q *retryExpiryQueue) ExpireModelLookups(context.Context) (int64, error) {
	if q.attempts.Add(1) == 1 || q.alwaysFail {
		return 0, errors.New("synthetic expiry failure")
	}
	return 0, nil
}

func TestModelExpiryRetriesAndCancels(t *testing.T) {
	logger := log.New(io.Discard, "", 0)
	q := &retryExpiryQueue{syntheticDispatchQueue: &syntheticDispatchQueue{}}
	if !expireModelLookupsUntilReady(t.Context(), q, logger, time.Millisecond) || q.attempts.Load() != 2 {
		t.Fatal("expiry did not retry")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	q = &retryExpiryQueue{syntheticDispatchQueue: &syntheticDispatchQueue{}, alwaysFail: true}
	if expireModelLookupsUntilReady(ctx, q, logger, time.Hour) {
		t.Fatal("cancelled expiry became ready")
	}
}

func TestModelBatchContinuationHonorsSweepAndCancellation(t *testing.T) {
	ticks := make(chan time.Time, 1)
	ticks <- time.Now()
	keep, sweep := modelBatchContinuation(t.Context(), t.Context(), ticks)
	if !keep || !sweep {
		t.Fatal("overdue sweep was not honored during backlog")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	keep, _ = modelBatchContinuation(ctx, t.Context(), ticks)
	if keep {
		t.Fatal("continued after cancellation")
	}
}

func TestModelGenerationRecoversChangedIdentity(t *testing.T) {
	var reads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/version":
			_, _ = w.Write([]byte(`{"api_version":81}`))
		case "/api/v1/invocations/identity":
			if reads.Add(1) == 1 {
				_, _ = w.Write([]byte(`{"archive_id":"archive","principal":"principal"}`))
				return
			}
			_, _ = w.Write([]byte(`{"archive_id":"archive","principal":"other"}`))
		}
	}))
	t.Cleanup(server.Close)
	svc, err := agentsview.NewService(config.ResolvedAgentsView{URL: server.URL, BrowserURL: server.URL, VerifyModels: true}, false)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	q := &expiryOrderingQueue{syntheticDispatchQueue: &syntheticDispatchQueue{finished: make(chan struct{})}}
	var owner modelGenerationOwner
	var ready atomic.Bool
	readySignal := make(chan struct{}, 1)
	t.Cleanup(func() { cancel(); owner.replace(t.Context(), nil) })
	startModelIdentityGenerationWithQueue(ctx, &owner, svc, q, daemon.NewEventBroadcaster(), log.New(io.Discard, "", 0), true, func(v bool) {
		ready.Store(v)
		if v {
			select {
			case readySignal <- struct{}{}:
			default:
			}
		}
	})
	select {
	case <-readySignal:
	case <-ctx.Done():
		t.Fatal("generation did not reacquire identity")
	}
	snapshot, ok := svc.IdentitySnapshot()
	if !ok || snapshot.Identity.Principal != "other" || !ready.Load() {
		t.Fatal("replacement identity not ready")
	}
	if reads.Load() < 4 {
		t.Fatal("replacement identity was not refreshed")
	}
}

func TestModelGenerationPausesOnOldAPI(t *testing.T) {
	var reads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reads.Add(1)
		_, _ = w.Write([]byte(`{"api_version":80}`))
	}))
	t.Cleanup(server.Close)
	svc, err := agentsview.NewService(config.ResolvedAgentsView{URL: server.URL, BrowserURL: server.URL, VerifyModels: true}, false)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var owner modelGenerationOwner
	var ready atomic.Bool
	q := &expiryOrderingQueue{syntheticDispatchQueue: &syntheticDispatchQueue{finished: make(chan struct{})}}
	startModelIdentityGenerationWithQueue(ctx, &owner, svc, q, daemon.NewEventBroadcaster(), log.New(io.Discard, "", 0), true, ready.Store)
	owner.mu.Lock()
	generation := owner.current
	owner.mu.Unlock()
	select {
	case <-generation.done:
	case <-ctx.Done():
		t.Fatal("old API did not pause")
	}
	if reads.Load() != 1 || ready.Load() || q.claims.Load() != 0 {
		t.Fatal("old API retried or admitted work")
	}
}

func (q *expiryOrderingQueue) ExpireModelLookups(context.Context) (int64, error) {
	q.expired.Store(true)
	return 0, nil
}

func (q *expiryOrderingQueue) ClaimModelLookup(ctx context.Context, archive, principal string, lease time.Duration) (*db.ModelLookupClaim, error) {
	q.claims.Add(1)
	if !q.expired.Load() {
		q.claimBeforeExpiry.Store(true)
	}
	return q.syntheticDispatchQueue.ClaimModelLookup(ctx, archive, principal, lease)
}

func (q *identityTrackingQueue) ClaimModelLookup(ctx context.Context, archive, principal string, lease time.Duration) (*db.ModelLookupClaim, error) {
	select {
	case q.claims <- principal:
	default:
	}
	return q.syntheticDispatchQueue.ClaimModelLookup(ctx, archive, principal, lease)
}

// The owner is the same cancellation/join boundary used by daemon reload.
func TestModelGenerationReloadIsolationSynthetic(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var newPrincipal atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/version":
			_, _ = w.Write([]byte(`{"api_version":81}`))
		case "/api/v1/invocations/identity":
			if newPrincipal.Load() {
				_, _ = w.Write([]byte(`{"archive_id":"archive","principal":"new"}`))
			} else {
				_, _ = w.Write([]byte(`{"archive_id":"archive","principal":"principal"}`))
			}
		case "/api/v1/invocations/model":
			close(entered)
			<-release
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) })
	cfg := config.ResolvedAgentsView{URL: server.URL, BrowserURL: server.URL, VerifyModels: true}
	svc, err := agentsview.NewService(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	request := `{"state":"pending","archive_id":"archive","principal":"principal","agent":"codex","session_id":"123e4567-e89b-12d3-a456-426614174000","written_at":"2026-01-01T00:00:00Z","attempts":0}`
	q := &identityTrackingQueue{syntheticDispatchQueue: &syntheticDispatchQueue{claim: &db.ModelLookupClaim{UID: "old", Token: "token", Request: request}, finished: make(chan struct{})}, claims: make(chan string, 16)}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var owner modelGenerationOwner
	t.Cleanup(func() { cancel(); owner.replace(t.Context(), nil) })
	start := func() {
		startModelIdentityGenerationWithQueue(ctx, &owner, svc, q, daemon.NewEventBroadcaster(), log.New(io.Discard, "", 0), true)
	}
	start()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("old POST did not start")
	}
	svc.InvalidateIdentity()
	joined := make(chan struct{})
	go func() { owner.replace(ctx, nil); close(joined) }()
	select {
	case <-joined:
	case <-ctx.Done():
		t.Fatal("old worker did not cancel and join")
	}
	changed := cfg
	changed.URL = "http://127.0.0.1:1"
	if swapped, err := svc.Reload(changed, false); err != nil || swapped {
		t.Fatalf("changed target reload=%v err=%v", swapped, err)
	}
	if _, ok := svc.IdentitySnapshot(); ok {
		t.Fatal("failed reload retained identity")
	}
	q.mu.Lock()
	q.claim = &db.ModelLookupClaim{UID: "old", Token: "token2", Request: request}
	q.mu.Unlock()
	newPrincipal.Store(true)
	if swapped, err := svc.Reload(cfg, false); err != nil || !swapped {
		t.Fatalf("reload=%v err=%v", swapped, err)
	}
	start()
	for {
		select {
		case principal := <-q.claims:
			if principal == "new" {
				q.mu.Lock()
				remaining := q.claim
				q.mu.Unlock()
				if remaining == nil {
					t.Fatal("new principal claimed old identity row")
				}
				return
			}
		case <-ctx.Done():
			t.Fatal("replacement worker did not claim with new principal")
		}
	}
}

type expiryOnlyStorage struct {
	db.Storage
	*syntheticDispatchQueue
	expired chan struct{}
}

func (s *expiryOnlyStorage) ExpireModelLookups(context.Context) (int64, error) {
	close(s.expired)
	return 0, nil
}

func TestModelWorkerExpiresWithoutTargetSynthetic(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	workers := newDaemonWorkerGroup()
	store := &expiryOnlyStorage{syntheticDispatchQueue: &syntheticDispatchQueue{}, expired: make(chan struct{})}
	startModelWorker(ctx, workers, store, daemon.NewEventBroadcaster(), log.New(io.Discard, "", 0))
	select {
	case <-store.expired:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("expiry did not run without a target")
	}
	cancel()
	waitCtx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	if !workers.Wait(waitCtx) {
		t.Fatal("expiry worker did not stop")
	}
}

func TestModelGenerationNativeSQLiteSynthetic(t *testing.T) {
	posted := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/version":
			_, _ = w.Write([]byte(`{"api_version":81}`))
		case "/api/v1/invocations/identity":
			_, _ = w.Write([]byte(`{"archive_id":"archive","principal":"principal"}`))
		case "/api/v1/invocations/model":
			close(posted)
			_, _ = w.Write([]byte(`{"state":"recorded","agent":"codex","model":"model","matched_by":"window"}`))
		}
	}))
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	store, err := sqlitestore.Open(ctx, filepath.Join(t.TempDir(), "synthetic.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	project, err := store.CreateProject(ctx, "synthetic")
	if err != nil {
		t.Fatal(err)
	}
	svc, err := agentsview.NewService(config.ResolvedAgentsView{URL: srv.URL, BrowserURL: srv.URL, VerifyModels: true}, false)
	if err != nil {
		t.Fatal(err)
	}
	identity, err := svc.VerifiedIdentity(ctx)
	if err != nil {
		t.Fatal(err)
	}
	writeCtx := transcript.WithInvocation(ctx, &transcript.Invocation{Agent: "codex", SessionID: "123e4567-e89b-12d3-a456-426614174000", WrittenAt: time.Now().UTC().Format(time.RFC3339Nano)})
	writeCtx = db.WithVerifiedModelLookupIdentity(writeCtx, identity.ArchiveID, identity.Principal)
	_, _, err = store.CreateIssue(writeCtx, db.CreateIssueParams{ProjectID: project.ID, Title: "synthetic", Author: "test"})
	if err != nil {
		t.Fatal(err)
	}
	var owner modelGenerationOwner
	startModelIdentityGenerationWithQueue(ctx, &owner, svc, store, daemon.NewEventBroadcaster(), log.New(io.Discard, "", 0), true)
	t.Cleanup(func() { cancel(); owner.replace(t.Context(), nil) })
	select {
	case <-posted:
	case <-ctx.Done():
		t.Fatal("native event did not reach model endpoint")
	}
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var count int
		if err := store.QueryRowContext(ctx, `SELECT count(*) FROM events WHERE model = 'model' AND harness = 'codex' AND matched_by = 'window'`).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count == 1 {
			break
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatal("verified label was not stored")
		}
	}
	// Joining waits for response handling and prevents a goroutine outliving the store.
	owner.replace(ctx, nil)
}

func (q *syntheticDispatchQueue) ExpireModelLookups(context.Context) (int64, error) { return 0, nil }
func (q *syntheticDispatchQueue) ClaimModelLookup(_ context.Context, archive, principal string, _ time.Duration) (*db.ModelLookupClaim, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if archive != "archive" || principal != "principal" {
		return nil, nil
	}
	c := q.claim
	q.claim = nil
	return c, nil
}
func (q *syntheticDispatchQueue) GuardModelLookup(context.Context, string, string) (bool, error) {
	return true, nil
}
func (q *syntheticDispatchQueue) RetryModelLookup(context.Context, string, string, time.Duration) (bool, error) {
	return true, nil
}
func (q *syntheticDispatchQueue) FinishModelLookup(context.Context, string, string, string, string, string, string, string) (bool, error) {
	close(q.finished)
	return true, nil
}

func TestModelGenerationDispatchSynthetic(t *testing.T) {
	for _, block := range []bool{false, true} {
		t.Run(map[bool]string{false: "verified", true: "invalidate blocked dispatch"}[block], func(t *testing.T) {
			entered := make(chan struct{})
			releaseServer := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/version":
					_, _ = w.Write([]byte(`{"api_version":81}`))
				case "/api/v1/invocations/identity":
					_, _ = w.Write([]byte(`{"archive_id":"archive","principal":"principal"}`))
				case "/api/v1/invocations/model":
					_, _ = io.Copy(io.Discard, r.Body)
					close(entered)
					if block {
						<-releaseServer
						return
					}
					_, _ = w.Write([]byte(`{"state":"recorded","agent":"codex","model":"model","matched_by":"window"}`))
				}
			}))
			t.Cleanup(srv.Close)
			t.Cleanup(func() { close(releaseServer) })
			svc, err := agentsview.NewService(config.ResolvedAgentsView{URL: srv.URL, BrowserURL: srv.URL, VerifyModels: true}, false)
			if err != nil {
				t.Fatal(err)
			}
			q := &expiryOrderingQueue{syntheticDispatchQueue: &syntheticDispatchQueue{finished: make(chan struct{}), claim: &db.ModelLookupClaim{UID: "event", Token: "token", Request: `{"state":"pending","archive_id":"archive","principal":"principal","agent":"codex","session_id":"123e4567-e89b-12d3-a456-426614174000","written_at":"2026-01-01T00:00:00Z","attempts":0}`}}}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			var owner modelGenerationOwner
			var ready atomic.Bool
			startModelIdentityGenerationWithQueue(ctx, &owner, svc, q, daemon.NewEventBroadcaster(), log.New(io.Discard, "", 0), true, ready.Store)
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal("POST not dispatched")
			}
			if !q.expired.Load() || q.claimBeforeExpiry.Load() {
				t.Fatal("claim occurred before startup expiry")
			}
			if !ready.Load() {
				t.Fatal("dispatch began without readiness")
			}
			if block {
				svc.InvalidateIdentity()
				joined := make(chan struct{})
				go func() { owner.replace(ctx, nil); close(joined) }()
				select {
				case <-joined:
				case <-ctx.Done():
					t.Fatal("worker did not cancel and join while POST remained blocked")
				}
				select {
				case <-q.finished:
					t.Fatal("cancelled request finished")
				default:
				}
			} else {
				select {
				case <-q.finished:
				case <-ctx.Done():
					t.Fatal("result not stored")
				}
				owner.replace(ctx, nil)
			}
			if ready.Load() {
				t.Fatal("readiness survived generation exit")
			}
		})
	}
}
