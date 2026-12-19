package daemon

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"go.kenn.io/kata/internal/agentsview"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/transcript"
)

func TestIdentityAdmission(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/version":
			_, _ = w.Write([]byte(`{"api_version":81}`))
		case "/api/v1/invocations/identity":
			_, _ = w.Write([]byte(`{"archive_id":"archive","principal":"principal"}`))
		}
	}))
	t.Cleanup(upstream.Close)
	service, err := agentsview.NewService(config.ResolvedAgentsView{URL: upstream.URL, VerifyModels: true}, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.VerifiedIdentity(t.Context()); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	invocation, err := transcript.FormatInvocation(transcript.Invocation{Agent: "codex", SessionID: "123e4567-e89b-42d3-a456-426614174000", WrittenAt: now.Format(time.RFC3339Nano)}, now)
	if err != nil {
		t.Fatal(err)
	}
	check := func(enabled bool, marker string, native, derived, want bool) {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil)
		req.Header.Set(transcript.InvocationHeader, marker)
		handler := withEventTeammateIdentity(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			if r.Header.Get(transcript.InvocationHeader) != "" {
				t.Error("invocation header was forwarded")
			}
			ctx := r.Context()
			if derived {
				ctx = db.WithoutModelLookupInvocation(ctx)
			}
			pending, _ := db.PendingModelLookup(ctx, "issue.created", native, now)
			if (pending != nil) != want {
				t.Errorf("pending=%v, want eligible=%v", pending, want)
			}
		}), selfAuthenticatedRouteMatcher{}, service, enabled)
		handler.ServeHTTP(httptest.NewRecorder(), req)
	}
	check(false, invocation, true, false, false)
	check(true, invocation, true, false, true)
	check(true, "invalid", true, false, false)
	check(true, invocation, false, false, false)
	check(true, invocation, true, true, false)
	// Simulate invalidation after readiness was observed but before snapshot.
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil)
	req.Header.Set(transcript.InvocationHeader, invocation)
	handler := withEventTeammateIdentityReady(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		pending, _ := db.PendingModelLookup(r.Context(), "issue.created", true, now)
		if pending != nil {
			t.Error("admitted stale identity after invalidation")
		}
	}), selfAuthenticatedRouteMatcher{}, service, func() bool { service.InvalidateIdentity(); return true })
	handler.ServeHTTP(httptest.NewRecorder(), req)
	service.InvalidateIdentity()
	check(true, invocation, true, false, false)
}
