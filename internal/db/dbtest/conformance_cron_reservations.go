package dbtest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/uid"
)

func checkCronReservations(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "reserve-project")
	require.NoError(t, err)
	wfDef, err := cron.ParseWorkflow([]byte(`{"version":1,"steps":[{"key":"check","kind":"command","command":"true"}]}`))
	require.NoError(t, err)
	wf, _, err := store.PutCronWorkflow(ctx, db.PutCronWorkflow{ProjectID: project.ID, Name: "Nightly", Actor: "operator", Definition: wfDef})
	require.NoError(t, err)
	jobDef, err := cron.ParseJob([]byte(`{"version":1,"kind":"job","trigger":{"kind":"manual"},"action":{"kind":"execute","workflow_uid":"` + wf.UID + `"},"issue":{"kind":"per-run","title":"Run"},"overlap":"forbid","catchup":"skip"}`))
	require.NoError(t, err)
	job, _, err := store.PutCronJob(ctx, db.PutCronJob{ProjectID: project.ID, Name: "Daily", Actor: "operator", Definition: jobDef})
	require.NoError(t, err)
	in := db.CronReservationParams{ProjectID: project.ID, JobUID: job.UID, Actor: "worker", OccurrenceKey: "2026-12-23T10:00:00+01:00"}
	type result struct {
		r   db.CronReservationResult
		err error
	}
	results := make(chan result, 2)
	for range 2 {
		p := in
		p.RunUID, err = uid.New()
		require.NoError(t, err)
		go func() { r, e := store.ReserveCronOccurrence(ctx, p); results <- result{r, e} }()
	}
	a, b := <-results, <-results
	require.NoError(t, a.err)
	require.NoError(t, b.err)
	require.Equal(t, a.r.Winner, b.r.Winner)
	require.NotEqual(t, a.r.Conflict, b.r.Conflict)
	in.OccurrenceKey = "2026-12-23T09:00:00Z"
	in.RunUID = a.r.Winner.RunUID
	replay, err := store.ReserveCronOccurrence(ctx, in)
	require.NoError(t, err)
	require.True(t, replay.Replayed)
	got, err := store.CronReservation(ctx, in)
	require.NoError(t, err)
	require.Equal(t, a.r.Winner, got.Winner)
	for _, key := range []string{"", "request:bad", "today", "2026-12-23T09:00:00.1234567891Z"} {
		in.OccurrenceKey = key
		_, err = store.ReserveCronOccurrence(ctx, in)
		require.ErrorIs(t, err, cron.ErrInvalid)
	}
	in.OccurrenceKey = got.OccurrenceKey
	now := time.Now().UTC()
	ObserveAgedCronRun(t, store, project, job, "worker", now.Add(-72*time.Hour))
	ObserveAgedCronRun(t, store, project, job, "worker", now.Add(-48*time.Hour))
	for _, deleted := range []bool{false, true} {
		job, _, err = store.PutCronJob(ctx, db.PutCronJob{ProjectID: project.ID, UID: job.UID, ExpectedEventUID: job.DefinitionEventUID, Actor: "worker", Name: "Edited", Definition: jobDef, Deleted: deleted})
		require.NoError(t, err)
		replay, err = store.ReserveCronOccurrence(ctx, in)
		require.NoError(t, err)
		require.True(t, replay.Replayed)
	}
	other := in
	other.OccurrenceKey = "request:" + in.RunUID
	_, err = store.ReserveCronOccurrence(ctx, other)
	require.ErrorIs(t, err, db.ErrCronReservationPending)
	pruned, err := store.PruneCronRuns(ctx, db.PruneCronRuns{ProjectID: project.ID, Actor: "operator", Before: time.Now().UTC().Add(-24 * time.Hour), Keep: 1})
	require.NoError(t, err)
	require.Equal(t, 1, pruned.Pruned)
	target, err := store.CreateProject(ctx, "reserve-target")
	require.NoError(t, err)
	_, err = store.MergeProjects(ctx, db.MergeProjectsParams{SourceProjectID: project.ID, TargetProjectID: target.ID, Actor: "owner"})
	require.NoError(t, err)
	in.ProjectID = target.ID
	got, err = store.CronReservation(ctx, in)
	require.NoError(t, err)
	require.Equal(t, a.r.Winner, got.Winner)
	bindRejoinSpokes(t, store, target)
	_, err = store.ReserveCronOccurrence(ctx, in)
	require.ErrorIs(t, err, db.ErrFederatedReadOnly)
	_, err = store.LeaveFederationReplica(ctx, target.ID)
	require.NoError(t, err)
	_, err = store.ReserveCronOccurrence(ctx, in)
	require.ErrorIs(t, err, db.ErrCronReservationPending)
	native, err := store.CreateProject(ctx, "native-target")
	require.NoError(t, err)
	jobDef.Action = cron.Action{Kind: "execute", Prompt: "Review"}
	fresh, _, err := store.PutCronJob(ctx, db.PutCronJob{ProjectID: native.ID, Actor: "worker", Name: "Native", Definition: jobDef})
	require.NoError(t, err)
	_, err = store.MergeProjects(ctx, db.MergeProjectsParams{SourceProjectID: target.ID, TargetProjectID: native.ID, Actor: "owner"})
	require.NoError(t, err)
	in.ProjectID, in.JobUID = native.ID, fresh.UID
	_, err = store.ReserveCronOccurrence(ctx, in)
	require.ErrorIs(t, err, db.ErrCronReservationPending)
	_, _, err = store.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: native.ID, Actor: "owner", Force: true})
	require.NoError(t, err)
	_, err = store.PurgeProject(ctx, db.PurgeProjectParams{ProjectID: native.ID, Actor: "owner"})
	require.NoError(t, err)
	var count int
	require.NoError(t, store.(db.Transaction).QueryRowContext(ctx, "SELECT count(*) FROM meta WHERE key IN ($1,$2)", db.CronReservationCopyPrefix+native.UID, "cron_reservation."+job.UID+"."+in.OccurrenceKey).Scan(&count))
	require.Zero(t, count)
	return nil
}
