package federation

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestRunnerRecoversPurgeBaselineWithoutWake(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			if backend == "postgres" && testing.Short() {
				t.Skip("requires PostgreSQL")
			}
			ctx := t.Context()
			store, spoke := openPullRaceStore(t, backend)
			_, err := store.LeaveFederationReplica(ctx, spoke.ID)
			require.NoError(t, err)
			project, err := store.CreateProject(ctx, "baseline-hub")
			require.NoError(t, err)
			create := func(title string) db.Issue {
				t.Helper()
				issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Author: "worker", Title: title})
				require.NoError(t, err)
				return issue
			}
			first, second, retained := create("first"), create("second"), create("retained")
			before, err := store.EnableProjectFederation(ctx, project.ID, "worker")
			require.NoError(t, err)
			one, err := store.PurgeIssue(db.WithDeferredPurgeBaseline(ctx), first.ID, "first-operator", nil)
			require.NoError(t, err)
			require.NotNil(t, one.PurgeResetAfterEventID)
			work, ok := store.(db.PurgeBaselineStore)
			require.True(t, ok)
			pending, err := work.PendingPurgeBaselines(ctx)
			require.NoError(t, err)
			require.Equal(t, []int64{project.ID}, pending)

			// A second purge can commit after discovery. The worker must
			// rebuild from the current rows and attribute the latest purge.
			two, err := store.PurgeIssue(db.WithDeferredPurgeBaseline(ctx), second.ID, "second-operator", nil)
			require.NoError(t, err)
			require.NotNil(t, two.PurgeResetAfterEventID)
			page, err := store.ReadFederation(ctx, db.FederationReadParams{
				ProjectID: project.ID, AfterID: before.ReplayHorizonEventID, Limit: 100, Features: db.SupportedEventFeatures,
			})
			require.NoError(t, err)
			require.Equal(t, *two.PurgeResetAfterEventID, page.ResetAfterID)
			require.Empty(t, page.Events)

			canceled, cancel := context.WithCancel(ctx)
			cancel()
			require.ErrorIs(t, work.RefreshPendingPurgeBaseline(canceled, project.ID), context.Canceled)

			runner := &Runner{DB: store, PurgeBaselines: work, Wake: NewWakeQueue()}
			runner.Wake.WakeProject(project.ID)
			stop := errors.New("stop before publication")
			blocked := db.WithTransactionFence(ctx, func(context.Context, db.Transaction) error { return stop })
			require.ErrorIs(t, runner.RunOnce(blocked), stop)
			current, err := store.FederationBindingByProject(ctx, project.ID)
			require.NoError(t, err)
			require.Equal(t, before.ReplayHorizonEventID, current.ReplayHorizonEventID)

			// Lose the in-memory wake and all runner state.
			restarted := &Runner{DB: store, PurgeBaselines: work, Wake: NewWakeQueue()}
			require.NoError(t, restarted.RunOnce(ctx))
			after, err := store.FederationBindingByProject(ctx, project.ID)
			require.NoError(t, err)
			require.Greater(t, after.ReplayHorizonEventID, *two.PurgeResetAfterEventID)
			require.Equal(t, after.ReplayHorizonEventID-1, after.PullCursorEventID)
			page, err = store.ReadFederation(ctx, db.FederationReadParams{
				ProjectID: project.ID, AfterID: after.PullCursorEventID, Limit: 100, Features: db.SupportedEventFeatures,
			})
			require.NoError(t, err)
			require.Zero(t, page.ResetAfterID)
			var snapshots []string
			for _, e := range page.Events {
				if e.Type == "issue.snapshot" {
					snapshots = append(snapshots, db.EventIssueUID(e.IssueUID))
					require.Equal(t, "second-operator", e.Actor)
				}
			}
			require.Equal(t, []string{retained.UID}, snapshots)
			require.NoError(t, work.RefreshPendingPurgeBaseline(ctx, pending[0]))
			require.NoError(t, restarted.RunOnce(ctx))
			current, err = store.FederationBindingByProject(ctx, project.ID)
			require.NoError(t, err)
			require.Equal(t, after.ReplayHorizonEventID, current.ReplayHorizonEventID)
			pending, err = work.PendingPurgeBaselines(ctx)
			require.NoError(t, err)
			require.Empty(t, pending)

			// A later synchronous purge owns its own refresh. A stale
			// worker must not publish on that request's behalf.
			last := create("last")
			_, err = store.PurgeIssue(db.WithDeferredPurgeBaseline(ctx), retained.ID, "worker", nil)
			require.NoError(t, err)
			pending, err = work.PendingPurgeBaselines(ctx)
			require.NoError(t, err)
			require.Equal(t, []int64{project.ID}, pending)
			_, err = store.PurgeIssue(ctx, last.ID, "operator", nil)
			require.NoError(t, err)
			require.NoError(t, work.RefreshPendingPurgeBaseline(ctx, pending[0]))
			current, err = store.FederationBindingByProject(ctx, project.ID)
			require.NoError(t, err)
			require.Equal(t, after.ReplayHorizonEventID, current.ReplayHorizonEventID)
		})
	}
}

func TestPurgeBaselineRechecksObservedReset(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			if backend == "postgres" && testing.Short() {
				t.Skip("requires PostgreSQL")
			}
			ctx := t.Context()
			store, _ := openPullRaceStore(t, backend)
			work, ok := store.(db.PurgeBaselineStore)
			require.True(t, ok)
			source, err := store.CreateProject(ctx, "source-hub")
			require.NoError(t, err)
			target, err := store.CreateProject(ctx, "target-hub")
			require.NoError(t, err)
			for _, project := range []db.Project{source, target} {
				_, err := store.EnableProjectFederation(ctx, project.ID, "worker")
				require.NoError(t, err)
			}
			create := func(title string) db.Issue {
				t.Helper()
				issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: source.ID, Title: title, Author: "worker"})
				require.NoError(t, err)
				return issue
			}
			queue := func() int64 {
				t.Helper()
				issue := create("remove")
				log, err := store.PurgeIssue(db.WithDeferredPurgeBaseline(ctx), issue.ID, "worker", nil)
				require.NoError(t, err)
				require.NotNil(t, log.PurgeResetAfterEventID)
				return *log.PurgeResetAfterEventID
			}
			for _, workerFirst := range []bool{true, false} {
				cursor := queue()
				if workerFirst {
					require.NoError(t, work.RefreshPendingPurgeBaseline(ctx, source.ID))
				}
				binding, changed, err := store.RefreshProjectFederationBaseline(db.WithObservedFederationReset(ctx, cursor), source.ID, "federation")
				require.NoError(t, err)
				require.Equal(t, !workerFirst, changed)
				require.Greater(t, binding.ReplayHorizonEventID, cursor)
				require.NoError(t, work.RefreshPendingPurgeBaseline(ctx, source.ID))
				after, err := store.FederationBindingByProject(ctx, source.ID)
				require.NoError(t, err)
				require.Equal(t, binding.ReplayHorizonEventID, after.ReplayHorizonEventID)
			}

			// A stale source wake cannot cover a newer synchronous purge
			// that deleted the moved issue's original stream history.
			issue := create("move")
			_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
				IssueID: issue.ID, FromProjectID: source.ID, ToProjectID: target.ID,
				IfMatchRev: issue.Revision, Actor: "worker",
			})
			require.NoError(t, err)
			old := queue()
			before, err := store.FederationBindingByProject(ctx, source.ID)
			require.NoError(t, err)
			pending, err := work.PendingPurgeBaselines(ctx)
			require.NoError(t, err)
			require.Contains(t, pending, source.ID)
			_, err = store.PurgeIssue(ctx, issue.ID, "operator", nil)
			require.NoError(t, err)
			reset, err := store.PurgeResetCheck(ctx, old, source.ID)
			require.NoError(t, err)
			require.Greater(t, reset, old)
			pending, err = work.PendingPurgeBaselines(ctx)
			require.NoError(t, err)
			require.NotContains(t, pending, source.ID)
			require.NoError(t, work.RefreshPendingPurgeBaseline(ctx, source.ID))
			current, err := store.FederationBindingByProject(ctx, source.ID)
			require.NoError(t, err)
			require.Equal(t, before.ReplayHorizonEventID, current.ReplayHorizonEventID)
			metadata, err := store.ReadFederation(ctx, db.FederationReadParams{
				ProjectID: source.ID, Metadata: true, Features: db.SupportedEventFeatures,
			})
			require.NoError(t, err)
			require.Greater(t, metadata.Binding.ReplayHorizonEventID, reset)
		})
	}
}
