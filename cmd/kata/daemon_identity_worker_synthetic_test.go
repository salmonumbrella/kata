package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.kenn.io/kata/internal/agentsview"
	"go.kenn.io/kata/internal/config"
)

// The identity request is synthetic and deliberately held until cancellation.
// This exercises the daemon generation worker rather than a real archive.
func TestDaemonIdentityWorkerCancelJoinsBlockedAcquisition(t *testing.T) {
	entered := make(chan struct{})
	serverDone := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/version":
			_, _ = w.Write([]byte(`{"api_version":81}`))
		case "/api/v1/invocations/identity":
			close(entered)
			<-r.Context().Done()
			close(serverDone)
		}
	}))
	t.Cleanup(server.Close)
	service, err := agentsview.NewService(config.ResolvedAgentsView{URL: server.URL, BrowserURL: server.URL, VerifyModels: true}, false)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var owner modelGenerationOwner
	startModelIdentityGenerationWithQueue(ctx, &owner, service, nil, nil, nil, false)
	<-entered
	service.InvalidateIdentity()
	owner.replace(ctx, nil)
	<-serverDone
	if _, ok := service.IdentitySnapshot(); ok {
		t.Fatal("cancelled acquisition published an identity")
	}
}
