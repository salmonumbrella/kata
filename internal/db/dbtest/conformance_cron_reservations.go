package dbtest

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/uid"
)

func checkCronReservations(t *testing.T, store db.Storage, backend Backend) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "reserve-project")
	require.NoError(t, err)
	jobDef := cronValidationJob()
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
	t.Run("pause", func(t *testing.T) {
		_, e := store.SetCronProjectPause(ctx, db.SetCronProjectPauseIn{ProjectID: project.ID, Actor: "operator", Paused: true})
		require.NoError(t, e)
		again, e := store.ReserveCronOccurrence(ctx, in)
		require.NoError(t, e)
		require.True(t, again.Replayed)
		next := in
		next.OccurrenceKey = "request:" + in.RunUID
		_, e = store.ReserveCronOccurrence(ctx, next)
		require.ErrorIs(t, e, db.ErrCronReservationPending)
		_, e = store.SetCronProjectPause(ctx, db.SetCronProjectPauseIn{ProjectID: project.ID, Actor: "operator"})
		require.NoError(t, e)
	})
	for _, scope := range []string{"job", "project"} {
		t.Run("discard "+scope, func(t *testing.T) {
			p, j, _ := requestJobFixture(t, store, "discard-"+scope)
			next := in
			next.ProjectID, next.JobUID, next.OccurrenceKey = p.ID, j.UID, "2000-01-01T00:00:00Z"
			first, e := store.ReserveCronOccurrence(ctx, next)
			require.NoError(t, e)
			if scope == "job" {
				j.Definition.Enabled = false
				paused, _, e := store.PutCronJob(ctx, db.PutCronJob{ProjectID: p.ID, UID: j.UID, Name: j.Name, Definition: j.Definition, ExpectedEventUID: j.DefinitionEventUID, Actor: "operator"})
				require.NoError(t, e)
				_, e = store.ResumeCronJob(ctx, db.ResumeCronJobIn{ProjectID: p.ID, UID: j.UID, ExpectedEventUID: paused.DefinitionEventUID, Actor: "operator", DiscardMissed: true})
				require.NoError(t, e)
			} else {
				paused, e := store.SetCronProjectPause(ctx, db.SetCronProjectPauseIn{ProjectID: p.ID, Actor: "operator", Paused: true})
				require.NoError(t, e)
				_, e = store.SetCronProjectPause(ctx, db.SetCronProjectPauseIn{ProjectID: p.ID, Actor: "operator", ExpectedRevision: &paused.NewRevision, DiscardMissed: true})
				require.NoError(t, e)
			}
			again, e := store.ReserveCronOccurrence(ctx, next)
			require.NoError(t, e)
			require.True(t, again.Replayed)
			held, e := store.CronReservation(ctx, next)
			require.NoError(t, e)
			require.Equal(t, first.Winner, held.Winner)
			p, e = store.ProjectByID(ctx, p.ID)
			require.NoError(t, e)
			pass := db.CronPassoverFromMetadata(p.Metadata, j.UID)
			require.NotNil(t, pass)
			for _, key := range []string{pass.Through.Add(time.Nanosecond).Format(time.RFC3339Nano), "request:" + next.RunUID} {
				next.OccurrenceKey = key
				_, e = store.ReserveCronOccurrence(ctx, next)
				require.NoError(t, e)
			}
			for _, at := range []time.Time{pass.Through.Add(-time.Nanosecond), pass.Through} {
				next.OccurrenceKey = at.Format(time.RFC3339Nano)
				if grant, e := store.ReserveCronOccurrence(ctx, next); !errors.Is(e, db.ErrCronReservationPending) {
					t.Errorf("discarded %s: winner %q, err %v, want ErrCronReservationPending", next.OccurrenceKey, grant.Winner.RunUID, e)
				}
			}
		})
	}
	other, _, err := store.PutCronJob(ctx, db.PutCronJob{ProjectID: project.ID, Name: "Enabled", Actor: "worker", Definition: jobDef})
	require.NoError(t, err)
	for _, deleted := range []bool{false, true} {
		jobDef.Enabled = deleted
		job, _, err = store.PutCronJob(ctx, db.PutCronJob{ProjectID: project.ID, UID: job.UID, ExpectedEventUID: job.DefinitionEventUID, Actor: "worker", Name: "Edited", Definition: jobDef, Deleted: deleted})
		require.NoError(t, err)
		next := in
		next.OccurrenceKey = "2026-12-24T09:00:00Z"
		_, err = store.ReserveCronOccurrence(ctx, next)
		require.ErrorIs(t, err, db.ErrCronReservationPending)
		replay, err = store.ReserveCronOccurrence(ctx, in)
		require.NoError(t, err)
		require.True(t, replay.Replayed)
	}
	require.ErrorContains(t, requireAdoptionRefused(t, store, project.ID, false), "reservations")
	target, err := store.CreateProject(ctx, "reserve-target")
	require.NoError(t, err)
	_, err = store.MergeProjects(ctx, db.MergeProjectsParams{SourceProjectID: project.ID, TargetProjectID: target.ID, Actor: "owner"})
	require.NoError(t, err)
	in.ProjectID = target.ID
	bindRejoinSpokes(t, store, target)
	_, err = store.ReserveCronOccurrence(ctx, in)
	require.ErrorIs(t, err, db.ErrFederatedReadOnly)
	_, err = store.LeaveFederationReplica(ctx, target.ID)
	require.NoError(t, err)
	checkLeft := func(t *testing.T) {
		t.Helper()
		held, e := store.ReserveCronOccurrence(ctx, in)
		require.NoError(t, e)
		require.True(t, held.Replayed)
		require.Equal(t, a.r.Winner, held.Winner)
		next := in
		next.OccurrenceKey = "2026-12-25T09:00:00Z"
		next.JobUID = other.UID
		_, e = store.ReserveCronOccurrence(ctx, next)
		require.ErrorIs(t, e, db.ErrCronReservationPending)
	}
	t.Run("left", checkLeft)
	native, err := store.CreateProject(ctx, "native-target")
	require.NoError(t, err)
	_, err = store.MergeProjects(ctx, db.MergeProjectsParams{SourceProjectID: target.ID, TargetProjectID: native.ID, Actor: "owner"})
	require.NoError(t, err)
	in.ProjectID = native.ID
	t.Run("merged left", checkLeft)
	_, _, err = store.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: native.ID, Actor: "owner", Force: true})
	require.NoError(t, err)
	_, err = store.PurgeProject(ctx, db.PurgeProjectParams{ProjectID: native.ID, Actor: "owner"})
	require.NoError(t, err)
	var count int
	require.NoError(t, store.(db.Transaction).QueryRowContext(ctx, "SELECT count(*) FROM meta WHERE key IN ($1,$2)", db.CronReservationCopyPrefix+job.UID, "cron_reservation."+job.UID+"."+in.OccurrenceKey).Scan(&count))
	require.Zero(t, count)
	t.Run("native into imported", func(t *testing.T) {
		source := backend.Open(t)
		t.Cleanup(func() { require.NoError(t, source.Close()) })
		foreign, e := source.CreateProject(ctx, "foreign")
		require.NoError(t, e)
		records, e := CollectImportRecords(ctx, source, db.ExportFilter{ProjectID: &foreign.ID, IncludeDeleted: true})
		require.NoError(t, e)
		require.NoError(t, store.ImportReplay(ctx, records, db.ImportOptions{MergeProject: true}))
		dest, e := store.ProjectByName(ctx, foreign.Name)
		require.NoError(t, e)
		local, e := store.CreateProject(ctx, "local")
		require.NoError(t, e)
		live, _, e := store.PutCronJob(ctx, db.PutCronJob{ProjectID: local.ID, Name: "Live", Actor: "worker", Definition: jobDef})
		require.NoError(t, e)
		params := in
		params.ProjectID, params.JobUID = local.ID, live.UID
		_, e = store.MergeProjects(ctx, db.MergeProjectsParams{SourceProjectID: local.ID, TargetProjectID: dest.ID, Actor: "owner"})
		require.NoError(t, e)
		params.ProjectID = dest.ID
		params.OccurrenceKey = "request:" + params.RunUID
		_, e = store.ReserveCronOccurrence(ctx, params)
		require.NoError(t, e)
	})
	return nil
}
