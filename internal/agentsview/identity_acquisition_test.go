package agentsview

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"go.kenn.io/kata/internal/config"
)

func TestAcquireIdentityErrorClassification(t *testing.T) {
	for _, tc := range []struct {
		status, version int
		permanent       bool
	}{
		{401, 81, true}, {403, 81, true}, {404, 81, true}, {200, 80, true}, {429, 81, false}, {500, 81, false},
	} {
		t.Run(fmt.Sprintf("status_%d_version_%d", tc.status, tc.version), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.status != 200 {
					w.WriteHeader(tc.status)
					return
				}
				_, _ = fmt.Fprintf(w, `{"api_version":%d}`, tc.version)
			}))
			defer server.Close()
			client, err := NewClient(config.ResolvedAgentsView{URL: server.URL}, false)
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.AcquireIdentity(t.Context())
			if err == nil || IsPermanentAttributionError(err) != tc.permanent {
				t.Fatalf("error=%v, permanent=%v", err, IsPermanentAttributionError(err))
			}
		})
	}
}

func TestAcquireIdentityConnection(t *testing.T) {
	for _, closeVersion := range []bool{false, true} {
		t.Run(map[bool]string{false: "same connection", true: "closed version connection"}[closeVersion], func(t *testing.T) {
			var versionRemote string
			var identities atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/version":
					versionRemote = r.RemoteAddr
					if closeVersion {
						w.Header().Set("Connection", "close")
					}
					_, _ = w.Write([]byte(`{"api_version":81}`))
				case "/api/v1/invocations/identity":
					identities.Add(1)
					if r.RemoteAddr != versionRemote {
						t.Error("identity used a different connection")
					}
					_, _ = w.Write([]byte(`{"archive_id":"archive","principal":"principal"}`))
				}
			}))
			defer server.Close()
			client, err := NewClient(config.ResolvedAgentsView{URL: server.URL}, false)
			if err != nil {
				t.Fatal(err)
			}
			identity, err := client.AcquireIdentity(t.Context())
			if closeVersion {
				if err == nil || identities.Load() != 0 {
					t.Fatalf("closed connection: identity=%+v err=%v requests=%d", identity, err, identities.Load())
				}
				return
			}
			if err != nil || identity != (AttributionIdentity{ArchiveID: "archive", Principal: "principal"}) || identities.Load() != 1 {
				t.Fatalf("identity=%+v err=%v requests=%d", identity, err, identities.Load())
			}
		})
	}
}
