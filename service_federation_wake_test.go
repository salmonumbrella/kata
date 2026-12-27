package kata

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/federation/federationtest"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/testenv/pgenv"
)

func TestServiceFederationSearchWakes(t *testing.T) {
	ctx := t.Context()
	dsn, cleanup := pgenv.NewPostgresWithPgvectorContainer(t, ctx)
	t.Cleanup(cleanup)
	endpoint := testenv.NewEmbeddingServer(t, func(string) []float32 { return []float32{1, 0} })
	s, err := New(ctx, Config{
		DSN:        dsn,
		Auth:       AuthConfig{TrustCallerAuthentication: true},
		Embeddings: EmbeddingsConfig{BaseURL: endpoint.URL, Model: "test", Dims: 2, TrustPrivateNetwork: true},
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- s.embeddingReconciler.Run(runCtx) }()
	defer func() {
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
	}()
	var last time.Time
	waitForPass := func() {
		//nolint:kennlint // sleeptest: Postgres and the worker require real I/O.
		require.Eventually(t, func() bool {
			at := s.embeddingReconciler.Health().LastSuccessAt
			if at == nil || !at.After(last) {
				return false
			}
			last = *at
			return true
		}, 5*time.Second, 10*time.Millisecond)
	}
	waitForPass()
	federationtest.CheckRelayResetWakes(t, s.federationRunner, waitForPass)
}
