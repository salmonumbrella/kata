package agentsview

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"go.kenn.io/kata/internal/config"
)

func TestBoundInvocationConnection(t *testing.T) {
	for _, closeIdentity := range []bool{false, true} {
		t.Run(map[bool]string{false: "same connection", true: "closed identity connection"}[closeIdentity], func(t *testing.T) {
			var posts atomic.Int32
			var identityRemote string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/version":
					_, _ = w.Write([]byte(`{"api_version":81}`))
				case "/api/v1/invocations/identity":
					identityRemote = r.RemoteAddr
					if closeIdentity {
						w.Header().Set("Connection", "close")
					}
					_, _ = w.Write([]byte(`{"archive_id":"archive","principal":"principal"}`))
				case "/api/v1/invocations/model":
					posts.Add(1)
					if r.RemoteAddr != identityRemote {
						t.Error("lookup used a different connection")
					}
					var req InvocationModelRequest
					if json.UnmarshalRead(r.Body, &req) != nil || req.ArchiveID != "archive" || req.Principal != "principal" {
						t.Error("missing identity binding")
					}
					_, _ = w.Write([]byte(`{"state":"recorded","agent":"codex","model":"model","matched_by":"window"}`))
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			result, err := BoundInvocation(t.Context(), config.ResolvedAgentsView{URL: server.URL}, false, AttributionIdentity{ArchiveID: "archive", Principal: "principal"}, InvocationModelRequest{Agent: "codex", SessionID: "123e4567-e89b-12d3-a456-426614174000", At: "2026-01-01T10:00:01Z"})
			if closeIdentity {
				if err == nil || posts.Load() != 0 {
					t.Fatal("closed connection allowed lookup")
				}
				return
			}
			if err != nil || result.Model != "model" || posts.Load() != 1 {
				t.Fatalf("result=%+v err=%v posts=%d", result, err, posts.Load())
			}
		})
	}
}

func TestBoundInvocationGuardAndClosingResponses(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		guardFails bool
		wantPost   bool
		wantErr    bool
	}{
		{"expired guard", 200, true, false, true},
		{"closing success", 200, false, true, false},
		{"closing rate limit", 429, false, true, true},
		{"closing server failure", 503, false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/version":
					_, _ = w.Write([]byte(`{"api_version":81}`))
				case "/api/v1/invocations/identity":
					_, _ = w.Write([]byte(`{"archive_id":"archive","principal":"principal"}`))
				case "/api/v1/invocations/model":
					posts.Add(1)
					w.Header().Set("Connection", "close")
					w.WriteHeader(tc.status)
					if tc.status == 200 {
						_, _ = w.Write([]byte(`{"state":"recorded","agent":"codex","model":"model","matched_by":"window"}`))
					}
				}
			}))
			defer server.Close()
			_, err := BoundInvocation(t.Context(), config.ResolvedAgentsView{URL: server.URL}, false, AttributionIdentity{ArchiveID: "archive", Principal: "principal"}, InvocationModelRequest{Agent: "codex", SessionID: "123e4567-e89b-12d3-a456-426614174000", At: "2026-01-01T10:00:01Z"}, func(context.Context) error {
				if tc.guardFails {
					return errors.New("expired")
				}
				return nil
			})
			if (err != nil) != tc.wantErr || (posts.Load() == 1) != tc.wantPost {
				t.Fatalf("err=%v posts=%d", err, posts.Load())
			}
			if tc.status >= 400 {
				if _, ok := errors.AsType[*attributionPermanentError](err); ok {
					t.Fatalf("transient status classified permanent: %v", err)
				}
			}
		})
	}
}
