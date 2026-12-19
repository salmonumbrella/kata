package daemon

import (
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/testfix"
)

func TestCronEligibilityCapacityAndConcurrentRevoke(t *testing.T) {
	store, err := testfix.OpenSQLite(t.Context(), filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	p, err := store.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	cfg := ServerConfig{DB: store}
	reg := cronEligibility{epoch: runtimeRegistryUID(1), clock: time.Now, limit: 1, grants: map[cronRuntimeKey]runtimeGrant{}}
	grant := api.RuntimeGrant{Reporter: "owner", Adapter: "example", ExecutionActor: "worker"}
	a := runtimeAuthority{kind: "owner", origin: store.InstanceUID()}
	id := runtimeRegistryUID(2)
	first, err := reg.change(t.Context(), cfg, p, id, &grant)
	require.NoError(t, err)
	c := cron.RuntimeConfirmation{Epoch: first.Body.Epoch, Generation: first.Body.Generation, Sequence: 2, Adapter: "example", IntervalSeconds: 10}
	_, err = reg.report(t.Context(), cfg, p, id, a, &c)
	require.NoError(t, err)
	_, err = reg.change(t.Context(), cfg, p, runtimeRegistryUID(3), &grant)
	require.ErrorContains(t, err, "capacity")
	c.Sequence = 1
	_, err = reg.report(t.Context(), cfg, p, id, a, &c)
	require.ErrorContains(t, err, "stale")
	c.Sequence = 3
	c.Active = true
	var group sync.WaitGroup
	group.Go(func() { _, _ = reg.report(t.Context(), cfg, p, id, a, &c) })
	_, err = reg.change(t.Context(), cfg, p, id, nil)
	group.Wait()
	require.NoError(t, err)
	_, err = reg.report(t.Context(), cfg, p, id, a, &c)
	require.Error(t, err)
	_, err = reg.change(t.Context(), cfg, p, runtimeRegistryUID(3), &grant)
	require.NoError(t, err)
}
