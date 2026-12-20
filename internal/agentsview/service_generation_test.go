package agentsview

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"go.kenn.io/kata/internal/config"
)

func TestRefreshIdentityChangedFencesGeneration(t *testing.T) {
	var changed atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/version":
			_, _ = w.Write([]byte(`{"api_version":81}`))
		case "/api/v1/invocations/identity":
			if changed.Load() {
				_, _ = w.Write([]byte(`{"archive_id":"archive","principal":"new"}`))
			} else {
				_, _ = w.Write([]byte(`{"archive_id":"archive","principal":"old"}`))
			}
		}
	}))
	t.Cleanup(server.Close)
	s, err := NewService(config.ResolvedAgentsView{URL: server.URL, BrowserURL: server.URL, VerifyModels: true}, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.VerifiedIdentity(t.Context()); err != nil {
		t.Fatal(err)
	}
	snapshot, ok := s.IdentitySnapshot()
	if !ok {
		t.Fatal("missing identity")
	}
	if err := s.RefreshIdentity(t.Context(), snapshot); err != nil {
		t.Fatal(err)
	}
	changed.Store(true)
	if err := s.RefreshIdentity(t.Context(), snapshot); !errors.Is(err, ErrAttributionIdentityChanged) {
		t.Fatalf("refresh: %v", err)
	}
	if _, ok := s.IdentitySnapshot(); ok {
		t.Fatal("changed identity was published")
	}
	select {
	case <-snapshot.Context.Done():
	default:
		t.Fatal("old generation was not cancelled")
	}
	if !s.RenewChangedIdentity(snapshot) {
		t.Fatal("changed generation not renewed")
	}
	identity, err := s.VerifiedIdentity(t.Context())
	if err != nil || identity.Principal != "new" {
		t.Fatalf("renewed identity=%+v err=%v", identity, err)
	}
	if s.RenewChangedIdentity(snapshot) {
		t.Fatal("renewal token reused")
	}
	next, ok := s.IdentitySnapshot()
	if !ok {
		t.Fatal("missing renewed snapshot")
	}
	changed.Store(false)
	if err := s.RefreshIdentity(t.Context(), next); !errors.Is(err, ErrAttributionIdentityChanged) {
		t.Fatalf("second change: %v", err)
	}
	s.InvalidateIdentity()
	if s.RenewChangedIdentity(next) {
		t.Fatal("concurrent invalidation did not fence renewal")
	}
}

func TestRefreshIdentityReloadRace(t *testing.T) {
	var calls atomic.Int32
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/version":
			_, _ = w.Write([]byte(`{"api_version":81}`))
		case "/api/v1/invocations/identity":
			if calls.Add(1) == 2 {
				close(entered)
				<-release
			}
			_, _ = w.Write([]byte(`{"archive_id":"archive","principal":"old"}`))
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(unblock)
	cfg := config.ResolvedAgentsView{URL: server.URL, BrowserURL: server.URL, VerifyModels: true}
	s, err := NewService(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.VerifiedIdentity(t.Context()); err != nil {
		t.Fatal(err)
	}
	snapshot, ok := s.IdentitySnapshot()
	if !ok {
		t.Fatal("missing identity")
	}
	result := make(chan error, 1)
	go func() { result <- s.RefreshIdentity(t.Context(), snapshot) }()
	<-entered
	if swapped, err := s.Reload(cfg, false); err != nil || !swapped {
		t.Fatalf("reload=%v err=%v", swapped, err)
	}
	unblock()
	if err := <-result; !errors.Is(err, ErrDisabled) {
		t.Fatalf("stale refresh: %v", err)
	}
	if _, ok := s.IdentitySnapshot(); ok {
		t.Fatal("stale refresh published identity")
	}
	if s.RenewChangedIdentity(snapshot) {
		t.Fatal("reload allowed stale generation renewal")
	}
}

func TestIdentityGenerationInvalidatedOnReload(t *testing.T) {
	cfg := config.ResolvedAgentsView{URL: "http://127.0.0.1:12345", BrowserURL: "http://127.0.0.1:12345", VerifyModels: true}
	s, err := NewService(cfg, true)
	if err != nil {
		t.Fatal(err)
	}
	s.identity = &AttributionIdentity{ArchiveID: "archive", Principal: "principal"}
	snapshot, ok := s.IdentitySnapshot()
	if !ok {
		t.Fatal("expected verified snapshot")
	}
	changed := cfg
	changed.URL = "http://127.0.0.1:12346"
	if reloaded, err := s.Reload(changed, true); err != nil || reloaded {
		t.Fatalf("reload = %v, %v", reloaded, err)
	}
	if _, ok := s.IdentitySnapshot(); ok {
		t.Fatal("restart-required reload retained identity")
	}
	select {
	case <-snapshot.Context.Done():
	default:
		t.Fatal("generation was not cancelled")
	}
	if !s.Enabled() {
		t.Fatal("usage should remain enabled")
	}
}

func TestIdentityGenerationOptOut(t *testing.T) {
	cfg := config.ResolvedAgentsView{URL: "http://127.0.0.1:12345", BrowserURL: "http://127.0.0.1:12345", VerifyModels: true}
	s, err := NewService(cfg, true)
	if err != nil {
		t.Fatal(err)
	}
	s.identity = &AttributionIdentity{ArchiveID: "archive", Principal: "principal"}
	cfg.VerifyModels = false
	if reloaded, err := s.Reload(cfg, true); err != nil || !reloaded {
		t.Fatalf("reload = %v, %v", reloaded, err)
	}
	if _, ok := s.IdentitySnapshot(); ok {
		t.Fatal("opt-out retained identity")
	}
}

func TestInvalidateIdentityFencesPendingAcquisition(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/version":
			_, _ = w.Write([]byte(`{"api_version":81}`))
		case "/api/v1/invocations/identity":
			close(entered)
			<-release
			_, _ = w.Write([]byte(`{"archive_id":"archive","principal":"principal"}`))
		}
	}))
	t.Cleanup(server.Close)
	s, err := NewService(config.ResolvedAgentsView{URL: server.URL, BrowserURL: server.URL, VerifyModels: true}, false)
	if err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() { _, err := s.VerifiedIdentity(t.Context()); result <- err }()
	<-entered
	s.InvalidateIdentity()
	close(release)
	if err := <-result; err == nil {
		t.Fatal("pending acquisition survived invalidation")
	}
	if _, ok := s.IdentitySnapshot(); ok {
		t.Fatal("pending acquisition published identity")
	}
}

func TestRestartRequiredReloadFencesPendingAcquisition(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/version":
			_, _ = w.Write([]byte(`{"api_version":81}`))
		case "/api/v1/invocations/identity":
			close(entered)
			<-release
			_, _ = w.Write([]byte(`{"archive_id":"old","principal":"old"}`))
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(unblock)
	cfg := config.ResolvedAgentsView{URL: server.URL, BrowserURL: server.URL, VerifyModels: true}
	s, err := NewService(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() { _, err := s.VerifiedIdentity(t.Context()); result <- err }()
	<-entered
	cfg.URL = "http://127.0.0.1:1"
	if swapped, err := s.Reload(cfg, false); err != nil || swapped {
		t.Fatalf("reload=%v err=%v", swapped, err)
	}
	// Unblock the old response only after the failed reload has returned.
	unblock()
	if err := <-result; err == nil {
		t.Fatal("old acquisition published after failed reload")
	}
	if _, ok := s.IdentitySnapshot(); ok {
		t.Fatal("failed reload exposed an identity")
	}
}
