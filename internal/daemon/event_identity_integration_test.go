package daemon

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"go.kenn.io/kata/internal/agentsview"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/transcript"
)

// The enabled middleware is exercised only through its package-private test
// seam. Production server admission remains hard-disabled.
func TestIdentityAdmissionNativeWorkerSQLite(t *testing.T) {
	var posts atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/version":
			_, _ = w.Write([]byte(`{"api_version":81}`))
		case "/api/v1/invocations/identity":
			_, _ = w.Write([]byte(`{"archive_id":"archive","principal":"principal"}`))
		case "/api/v1/invocations/model":
			posts.Add(1)
			_, _ = w.Write([]byte(`{"state":"recorded","agent":"codex","model":"model","matched_by":"window"}`))
		}
	}))
	t.Cleanup(upstream.Close)
	cfg := config.ResolvedAgentsView{URL: upstream.URL, BrowserURL: upstream.URL, VerifyModels: true}
	svc, err := agentsview.NewService(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	identity, err := svc.VerifiedIdentity(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "synthetic.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	project, err := store.CreateProject(t.Context(), "synthetic")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	header, err := transcript.FormatInvocation(transcript.Invocation{Agent: "codex", SessionID: "123e4567-e89b-12d3-a456-426614174000", WrittenAt: now.Format(time.RFC3339Nano)}, now)
	if err != nil {
		t.Fatal(err)
	}
	write := func(title, marker string, service *agentsview.Service, derived bool) {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil)
		if marker != "" {
			req.Header.Set(transcript.InvocationHeader, marker)
		}
		h := withEventTeammateIdentity(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := r.Context()
			if derived {
				ctx = db.WithoutModelLookupInvocation(ctx)
			}
			if _, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: title, Author: "test"}); err != nil {
				t.Error(err)
				w.WriteHeader(500)
			}
		}), selfAuthenticatedRouteMatcher{}, service, true)
		response := httptest.NewRecorder()
		h.ServeHTTP(response, req)
		if response.Code != http.StatusOK {
			t.Fatalf("write %s: HTTP %d", title, response.Code)
		}
	}
	write("eligible", header, svc, false)
	write("missing marker", "", svc, false)
	write("missing identity", header, nil, false)
	write("derived", header, svc, true)
	var pending int
	if err := store.QueryRowContext(t.Context(), `SELECT count(*) FROM events WHERE model_lookup IS NOT NULL`).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	if pending != 1 {
		t.Fatalf("pending=%d, want one", pending)
	}
	worker := &agentsview.ModelWorker{Store: store, Config: cfg, Identity: identity}
	if err := worker.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	var verified int
	if err := store.QueryRowContext(t.Context(), `SELECT count(*) FROM events WHERE model='model' AND harness='codex' AND matched_by='window'`).Scan(&verified); err != nil {
		t.Fatal(err)
	}
	if posts.Load() != 1 || verified != 1 {
		t.Fatalf("posts=%d verified=%d", posts.Load(), verified)
	}
}
