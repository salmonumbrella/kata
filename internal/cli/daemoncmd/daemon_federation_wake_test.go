package daemoncmd

import (
	"log"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/federation/federationtest"
)

func TestDaemonFederationSearchWakes(t *testing.T) {
	store := federationtest.OpenRelayMatrixStore(t, "sqlite", false)
	workers := NewDaemonWorkerGroup()
	workers.Hold()
	publisher := httpd.NewEventPublisher(nil, nil)
	var wakes int
	runner := startFederationRunner(
		t.Context(), workers, nil, store, publisher, log.Default(), federation.NewSyncRetries(),
		federation.NewWakeQueue(), nil, func(string, int64, error) {}, func() { wakes++ },
	)
	federationtest.CheckRelayResetWakes(t, runner, func() {
		require.Equal(t, 1, wakes)
		wakes = 0
	})
	require.Zero(t, wakes, "quiet and failed syncs must not wake search")
}
