package daemon

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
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
	// Start the revoke while the report holds the registry lock, just
	// before it publishes the new acknowledgement.
	revoked := make(chan error, 1)
	reg.clock = func() time.Time {
		started := make(chan struct{})
		go func() {
			close(started)
			_, err := reg.change(t.Context(), cfg, p, id, nil)
			revoked <- err
		}()
		<-started
		return time.Now()
	}
	ack, err := reg.report(t.Context(), cfg, p, id, a, &c)
	reg.clock = time.Now
	require.NoError(t, err)
	require.NoError(t, <-revoked)
	require.Equal(t, c.Sequence, ack.Sequence)
	require.True(t, ack.Active)
	require.Empty(t, reg.grants)
	_, err = reg.report(t.Context(), cfg, p, id, a, &c)
	require.Error(t, err)
	_, err = reg.change(t.Context(), cfg, p, runtimeRegistryUID(3), &grant)
	require.NoError(t, err)

	other, err := store.CreateProject(t.Context(), "other-project")
	require.NoError(t, err)
	_, err = store.HardDeleteProject(t.Context(), p.ID)
	require.NoError(t, err)
	_, err = reg.change(t.Context(), cfg, other, id, &grant)
	require.NoError(t, err)
}

type runtimeEnrollmentStore struct {
	*sqlitestore.Store
	lists   int
	failure error
}

func (s *runtimeEnrollmentStore) ListProjectFederationEnrollments(ctx context.Context, id int64) ([]db.FederationEnrollment, error) {
	s.lists++
	if s.failure != nil {
		return nil, s.failure
	}
	return s.Store.ListProjectFederationEnrollments(ctx, id)
}

func TestCronEligibilityEnrollmentRead(t *testing.T) {
	ctx := t.Context()
	store, err := testfix.OpenSQLite(ctx, filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	p, err := store.CreateProject(ctx, "hub-project")
	require.NoError(t, err)
	_, err = store.EnableProjectFederation(ctx, p.ID, "tester")
	require.NoError(t, err)
	j := runtimeSelectionJob(t, store, p)
	reg := cronEligibility{epoch: runtimeRegistryUID(1), clock: time.Now, limit: 2, grants: map[cronRuntimeKey]runtimeGrant{}}
	for i := range 2 {
		id := runtimeRegistryUID(i + 2)
		e, err := store.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{ProjectID: &p.ID, Actor: "tester", Token: id + "-token", SpokeInstanceUID: id, Capabilities: "push,pull"})
		require.NoError(t, err)
		cfg := ServerConfig{DB: store}
		g, err := reg.change(ctx, cfg, p, id, &api.RuntimeGrant{Reporter: "enrollment", ReporterID: e.Enrollment.ID, ExecutionActor: "tester", Adapter: "example"})
		require.NoError(t, err)
		_, err = reg.report(ctx, cfg, p, id, runtimeEnrollment(e.Enrollment), &cron.RuntimeConfirmation{Epoch: reg.epoch, Generation: g.Body.Generation, Sequence: 1, Adapter: "example", IntervalSeconds: 10, Active: true, Selections: []cron.RuntimeSelection{{JobUID: j.UID, DefinitionEventUID: j.DefinitionEventUID}}})
		require.NoError(t, err)
	}
	counted := &runtimeEnrollmentStore{Store: store}
	cfg := ServerConfig{DB: counted}
	for _, failure := range []error{context.DeadlineExceeded, errors.Join(errRuntimeRevoked, db.ErrTransactionFinalizationFailed)} {
		counted.failure = failure
		out, err := reg.candidates(ctx, cfg, p, j.UID)
		var apiErr *api.APIError
		require.ErrorAs(t, err, &apiErr)
		require.Equal(t, http.StatusServiceUnavailable, apiErr.Status)
		require.Nil(t, out)
	}
	counted.failure = nil
	counted.lists = 0
	out, err := reg.candidates(ctx, cfg, p, j.UID)
	require.NoError(t, err)
	require.Len(t, out.Body.Candidates, 2)
	require.Equal(t, 1, counted.lists)
}

func runtimeSelectionJob(t *testing.T, store *sqlitestore.Store, p db.Project) db.CronJob {
	t.Helper()
	ctx := t.Context()
	d := cron.JobDefinition{Version: 1, Kind: "job", Enabled: true, Trigger: cron.Trigger{Kind: "interval", IntervalSeconds: 60}, Action: cron.Action{Kind: "execute", Prompt: "Inspect"}, Issue: &cron.IssuePolicy{Kind: "per-run", Title: "Inspection"}, Overlap: "forbid", Catchup: "all"}
	j, _, err := store.PutCronJob(ctx, db.PutCronJob{ProjectID: p.ID, Name: "Inspect", Actor: "tester", Definition: d})
	require.NoError(t, err)

	return j
}

type runtimeSelectionStore struct {
	*sqlitestore.Store
	duringRead func()
}

func (s runtimeSelectionStore) CronJob(ctx context.Context, project int64, id string) (db.CronJob, error) {
	s.duringRead()
	return s.Store.CronJob(ctx, project, id)
}

func TestCronEligibilityDuringSelectionRead(t *testing.T) {
	ctx := t.Context()
	store, err := testfix.OpenSQLite(ctx, filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	p, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	other, err := store.CreateProject(ctx, "other-project")
	require.NoError(t, err)
	j := runtimeSelectionJob(t, store, p)
	cfg := ServerConfig{DB: store}
	id := runtimeRegistryUID(2)
	grant := api.RuntimeGrant{Reporter: "owner", Adapter: "example", ExecutionActor: "worker"}
	a := runtimeAuthority{kind: "owner", origin: store.InstanceUID()}
	for _, op := range []string{"unrelated revoke", "replace", "withdraw", "invalidate", "retry", "cancel"} {
		t.Run(op, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			reg := cronEligibility{epoch: runtimeRegistryUID(1), clock: time.Now, limit: 2, grants: map[cronRuntimeKey]runtimeGrant{}}
			g, err := reg.change(ctx, cfg, p, id, &grant)
			require.NoError(t, err)
			_, err = reg.change(ctx, cfg, other, id, &grant)
			require.NoError(t, err)
			c := cron.RuntimeConfirmation{Epoch: reg.epoch, Generation: g.Body.Generation, Sequence: 1, Adapter: "example", IntervalSeconds: 10, Active: true, Selections: []cron.RuntimeSelection{{JobUID: j.UID, DefinitionEventUID: j.DefinitionEventUID}}}
			_, err = reg.report(ctx, cfg, p, id, a, &c)
			require.NoError(t, err)
			c.Sequence++
			key := cronRuntimeKey{p.ID, id}
			// Interleave at the storage boundary without a timeout or scheduler dependency.
			var retry api.RuntimeAcknowledgement
			slow := runtimeSelectionStore{store, func() {
				require.True(t, reg.mu.TryLock(), "selection read blocks unrelated revocation")
				reg.mu.Unlock()
				switch op {
				case "unrelated revoke":
					_, err := reg.change(ctx, cfg, other, id, nil)
					require.NoError(t, err)
				case "replace":
					g, err = reg.change(ctx, cfg, p, id, &grant)
					require.NoError(t, err)
				case "withdraw":
					withdrawal := c
					withdrawal.Sequence++
					withdrawal.Active = false
					withdrawal.Selections = nil
					_, err := reg.report(ctx, cfg, p, id, a, &withdrawal)
					require.NoError(t, err)
				case "retry":
					retry, err = reg.report(ctx, cfg, p, id, a, &c)
					require.NoError(t, err)
				case "cancel":
					reg.clock = func() time.Time { cancel(); return time.Now() }
				case "invalidate":
					reg.mu.Lock()
					reg.invalidate(key, reg.grants[key].ack)
					reg.mu.Unlock()
				}
			}}
			ack, err := reg.report(ctx, ServerConfig{DB: slow}, p, id, a, &c)
			if op == "retry" {
				require.NoError(t, err)
				require.Equal(t, retry, ack)
				return
			}
			if op == "cancel" {
				require.ErrorIs(t, err, context.Canceled)
				require.Equal(t, c.Sequence-1, reg.grants[key].ack.Sequence)
				return
			}
			if op == "unrelated revoke" {
				require.NoError(t, err)
				require.NotContains(t, reg.grants, cronRuntimeKey{other.ID, id})
				return
			}
			require.Error(t, err)
			require.False(t, reg.grants[key].ack.Active)
			require.Equal(t, g.Body.Generation, reg.grants[key].ack.Generation)
		})
	}
}
