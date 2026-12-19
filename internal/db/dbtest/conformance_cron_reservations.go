package dbtest

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/uid"
)

// Contract: only one immutable successful request reserves a job occurrence.
func checkCronReservations(t *testing.T, s db.Storage, b Backend) error {
	ctx := t.Context()
	p, err := s.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	def := cronValidationJob()
	job, _, err := s.PutCronJob(ctx, db.PutCronJob{ProjectID: p.ID, Name: "Review", Actor: "worker", Definition: def})
	require.NoError(t, err)
	run, err := uid.New()
	require.NoError(t, err)
	in := db.CronReservation{ProjectUID: p.UID, JobUID: job.UID, RunUID: run, DefinitionEventUID: job.DefinitionEventUID, OccurrenceKey: "2030-01-02T03:04:05Z", Actor: "worker", ExecutorLabel: "executor-a"}
	// Compete through independent handles before any grant exists. Both
	// responses must identify the same winner, with a single audit below.
	other := in
	other.RunUID, err = uid.New()
	require.NoError(t, err)
	other.OccurrenceKey = "2030-01-02T04:04:05.000+01:00"
	other.ExecutorLabel = "executor-b"
	requests := [2]db.CronReservation{in, other}
	var results [2]db.CronReservationResult
	var errs [2]error
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, store := range []db.Storage{s, b.OpenSame(t, s)} {
		wg.Go(func() {
			<-start
			results[i], errs[i] = store.ReserveCronOccurrence(ctx, p.ID, requests[i], db.CronReservationOptions{})
		})
	}
	close(start)
	wg.Wait()
	winner := 0
	if errs[0] != nil {
		winner = 1
	}
	require.NoError(t, errs[winner])
	require.ErrorIs(t, errs[1-winner], db.ErrCronOccurrenceReserved)
	got, conflict := results[winner], results[1-winner]
	require.Equal(t, got.Grant, conflict.Grant)
	in, other = requests[winner], requests[1-winner]
	run = in.RunUID
	require.False(t, got.Replayed)
	require.NotNil(t, got.Event)
	require.Equal(t, in.RunUID, got.Grant.RunUID)
	require.Equal(t, s.InstanceUID(), got.Grant.AuthorityInstanceUID)
	require.False(t, got.Grant.CreatedAt.IsZero())
	in.OccurrenceKey = other.OccurrenceKey
	replay, err := s.ReserveCronOccurrence(ctx, p.ID, in, db.CronReservationOptions{})
	require.NoError(t, err)
	require.True(t, replay.Replayed)
	require.Nil(t, replay.Event)
	require.Equal(t, got.Grant, replay.Grant)
	for name, change := range map[string]func(*db.CronReservation){
		"key":      func(c *db.CronReservation) { c.OccurrenceKey = "2030-01-02T03:04:04Z" },
		"revision": func(c *db.CronReservation) { c.DefinitionEventUID = "01ARZ3NDEKTSV4RRFFQ69G5FAV" },
		"actor":    func(c *db.CronReservation) { c.Actor = "other" },
		"label":    func(c *db.CronReservation) { c.ExecutorLabel = "changed" },
	} {
		t.Run(name, func(t *testing.T) {
			changed := in
			change(&changed)
			_, e := s.ReserveCronOccurrence(t.Context(), p.ID, changed, db.CronReservationOptions{})
			require.ErrorIs(t, e, db.ErrCronReservationIdentity)
		})
	}
	records, err := CollectImportRecords(ctx, s, db.ExportFilter{IncludeDeleted: true})
	require.NoError(t, err)
	audits := 0
	for _, r := range records {
		if e, ok := r.(*db.EventExport); ok && e.Type == "project.cron_occurrence_reserved" {
			require.Equal(t, db.SystemProjectUID, e.ProjectUID)
			require.Equal(t, "worker", e.Actor)
			audits++
		}
	}
	require.Equal(t, 1, audits)
	var grantRow *db.CronReservationExport
	for _, record := range records {
		if v, ok := record.(*db.CronReservationExport); ok {
			grantRow = v
		}
	}
	require.NotNil(t, grantRow)
	for _, change := range []func(*db.CronReservationExport){
		func(r *db.CronReservationExport) { r.RunUID = other.RunUID },
		func(r *db.CronReservationExport) { r.OccurrenceKey = "2030-01-03T00:00:00Z" },
	} {
		duplicate := *grantRow
		change(&duplicate)
		require.Error(t, db.ValidateImportRecords(append(records, &duplicate)))
	}
	restored := b.Open(t)
	t.Cleanup(func() { require.NoError(t, restored.Close()) })
	require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
	replay, err = restored.ReserveCronOccurrence(ctx, p.ID, in, db.CronReservationOptions{})
	require.NoError(t, err)
	require.Equal(t, got.Grant, replay.Grant)
	for _, change := range []func(*db.CronReservationExport){
		func(r *db.CronReservationExport) { r.AuthorityInstanceUID = other.RunUID },
		func(r *db.CronReservationExport) { r.ProjectUID = other.RunUID },
		func(r *db.CronReservationExport) { r.OccurrenceKey = "2030-01-02T04:04:05+01:00" },
	} {
		saved := *grantRow
		change(grantRow)
		require.Error(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
		*grantRow = saved
		grant, err := restored.CronReservation(ctx, p.ID, p.UID, run, db.CronReservationOptions{})
		require.NoError(t, err)
		require.Equal(t, got.Grant, grant)
	}
	target, err := restored.CreateProject(ctx, "merge-target")
	require.NoError(t, err)
	snapshot, err := CollectImportRecords(ctx, restored, db.ExportFilter{IncludeDeleted: true})
	require.NoError(t, err)
	for i, r := range snapshot {
		if m, ok := r.(*db.MetaKV); ok && m.Key == db.CronOwnerPrefix+target.UID {
			snapshot = append(snapshot[:i], snapshot[i+1:]...)
			break
		}
	}
	require.NoError(t, restored.ImportReplay(ctx, snapshot, db.ImportOptions{}))
	merge := db.MergeProjectsParams{SourceProjectID: p.ID, TargetProjectID: target.ID, Actor: "worker"}
	_, err = restored.MergeProjects(ctx, merge)
	require.ErrorIs(t, err, db.ErrCronReservationPending)
	grant, err := restored.CronReservation(ctx, p.ID, p.UID, run, db.CronReservationOptions{})
	require.NoError(t, err)
	require.Equal(t, got.Grant, grant)
	merge.ReservationOwner = func(project, instance string) bool { return project == target.UID && instance == s.InstanceUID() }
	_, err = restored.MergeProjects(ctx, merge)
	require.NoError(t, err)
	moved := in
	moved.ProjectUID = target.UID
	replay, err = restored.ReserveCronOccurrence(ctx, target.ID, moved, db.CronReservationOptions{})
	require.NoError(t, err)
	require.True(t, replay.Replayed)
	moved.RunUID = other.RunUID
	conflict, err = restored.ReserveCronOccurrence(ctx, target.ID, moved, db.CronReservationOptions{})
	require.ErrorIs(t, err, db.ErrCronOccurrenceReserved)
	require.Equal(t, run, conflict.Grant.RunUID)
	// Existing observations do not need a grant, and pruning never frees the key.
	for _, id := range []string{run, other.RunUID} {
		_, err = s.ObserveCronRun(ctx, db.ObserveCronRun{ProjectID: p.ID, UID: id, JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, Actor: "worker", OccurrenceKey: &in.OccurrenceKey, Status: "succeeded", Summary: cron.Summary{Version: 1}})
		require.NoError(t, err)
	}
	pruned, err := s.PruneCronRuns(ctx, db.PruneCronRuns{ProjectID: p.ID, Actor: "worker", Before: time.Now().Add(time.Hour), Keep: 1})
	require.NoError(t, err)
	require.Equal(t, 1, pruned.Pruned)
	_, err = s.ReserveCronOccurrence(ctx, p.ID, other, db.CronReservationOptions{})
	require.ErrorIs(t, err, db.ErrCronOccurrenceReserved)
	for _, key := range []string{"2030-01-02T03:04:05.000000001Z", "request:" + run} {
		next := in
		next.RunUID, err = uid.New()
		require.NoError(t, err)
		next.OccurrenceKey = key
		result, err := s.ReserveCronOccurrence(ctx, p.ID, next, db.CronReservationOptions{})
		require.NoError(t, err)
		require.Equal(t, key, result.Grant.OccurrenceKey)
	}
	paused, err := s.SetCronProjectPause(ctx, db.SetCronProjectPauseIn{ProjectID: p.ID, Actor: "worker", Paused: true})
	require.NoError(t, err)
	missed := in
	missed.RunUID, err = uid.New()
	require.NoError(t, err)
	missed.OccurrenceKey = "2001-01-01T00:00:00Z"
	_, err = s.ReserveCronOccurrence(ctx, p.ID, missed, db.CronReservationOptions{})
	require.ErrorIs(t, err, db.ErrCronReservationPending)
	_, err = s.SetCronProjectPause(ctx, db.SetCronProjectPauseIn{ProjectID: p.ID, Actor: "worker", DiscardMissed: true, ExpectedRevision: &paused.Project.Revision})
	require.NoError(t, err)
	_, err = s.ReserveCronOccurrence(ctx, p.ID, missed, db.CronReservationOptions{})
	require.ErrorIs(t, err, db.ErrCronOccurrenceDiscarded)
	edited, _, err := s.PutCronJob(ctx, db.PutCronJob{ProjectID: p.ID, UID: job.UID, Name: job.Name, Definition: def, ExpectedEventUID: job.DefinitionEventUID, Actor: "worker"})
	require.NoError(t, err)
	other.DefinitionEventUID = edited.DefinitionEventUID
	_, err = s.ReserveCronOccurrence(ctx, p.ID, other, db.CronReservationOptions{})
	require.ErrorIs(t, err, db.ErrCronOccurrenceReserved, "editing a job must not reopen its occurrence")
	_, _, err = s.PutCronJob(ctx, db.PutCronJob{ProjectID: p.ID, UID: job.UID, Name: job.Name, Definition: def, ExpectedEventUID: edited.DefinitionEventUID, Actor: "worker", Deleted: true})
	require.NoError(t, err)
	replay, err = s.ReserveCronOccurrence(ctx, p.ID, in, db.CronReservationOptions{})
	require.NoError(t, err, "retained grant survives job tombstone")
	require.True(t, replay.Replayed)
	read, err := s.CronReservation(ctx, p.ID, p.UID, in.RunUID, db.CronReservationOptions{})
	require.NoError(t, err)
	require.Equal(t, got.Grant, read)
	second, err := s.CreateProject(ctx, "other-project")
	require.NoError(t, err)
	changed := in
	changed.ProjectUID = second.UID
	hidden, err := s.ReserveCronOccurrence(ctx, second.ID, changed, db.CronReservationOptions{})
	require.ErrorIs(t, err, db.ErrCronReservationIdentity)
	require.Empty(t, hidden.Grant.RunUID, "cross-project conflict must not disclose a grant")
	_, err = s.CronReservation(ctx, second.ID, second.UID, in.RunUID, db.CronReservationOptions{})
	require.ErrorIs(t, err, db.ErrNotFound)
	for _, key := range []string{"", strings.Repeat("é", 513), string([]byte{0xff})} {
		changed := in
		changed.OccurrenceKey = key
		_, err = s.ReserveCronOccurrence(ctx, p.ID, changed, db.CronReservationOptions{})
		require.ErrorIs(t, err, cron.ErrInvalid)
	}
	unknown := in
	unknown.RunUID, err = uid.New()
	require.NoError(t, err)
	unknown.JobUID = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	unknown.OccurrenceKey = "2030-01-02T03:04:06Z"
	_, err = s.ReserveCronOccurrence(ctx, p.ID, unknown, db.CronReservationOptions{})
	require.ErrorIs(t, err, db.ErrCronReservationPending)
	_, err = s.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{ProjectID: p.ID, HubURL: "https://daemon.example", HubProjectID: 42, HubProjectUID: "01ARZ3NDEKTSV4RRFFQ69G5FAV", Actor: "worker"})
	require.ErrorIs(t, err, db.ErrFederatedSpokeUnsupported, "adoption cannot discard root grants")
	_, err = s.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{ProjectID: p.ID, HubURL: "https://daemon.example", HubProjectID: 42, HubProjectUID: p.UID, Actor: "worker"})
	require.ErrorIs(t, err, db.ErrFederatedSpokeUnsupported)
	after, err := s.CronJob(ctx, p.ID, job.UID)
	require.NoError(t, err)
	require.NotNil(t, after.DeletedAt)
	// An authority transition must not discard retained root exclusions.
	_, err = s.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: p.ID, Role: db.FederationRoleSpoke, HubURL: "https://daemon.example", HubProjectID: p.ID, HubProjectUID: p.UID, Enabled: true})
	require.Error(t, err, "a root with retained grants cannot become a replica")
	replica, err := s.CreateProject(ctx, "replica-project")
	require.NoError(t, err)
	replicaJob, _, err := s.PutCronJob(ctx, db.PutCronJob{ProjectID: replica.ID, Name: "Review", Actor: "worker", Definition: def})
	require.NoError(t, err)
	_, err = s.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: replica.ID, Role: db.FederationRoleSpoke, HubURL: "https://daemon.example", HubProjectID: replica.ID, HubProjectUID: replica.UID, Enabled: true})
	require.NoError(t, err)
	require.NoError(t, s.AdmitCronReservationForward(ctx, replica.ID, replica.UID, db.CronAccessCheck{}))
	candidate := in
	candidate.ProjectUID = replica.UID
	candidate.JobUID = replicaJob.UID
	candidate.DefinitionEventUID = replicaJob.DefinitionEventUID
	candidate.RunUID, err = uid.New()
	require.NoError(t, err)
	_, err = s.ReserveCronOccurrence(ctx, replica.ID, candidate, db.CronReservationOptions{})
	require.ErrorIs(t, err, db.ErrCronReservationPending)
	_, err = s.LeaveFederationReplica(ctx, replica.ID)
	require.NoError(t, err)
	_, err = s.EnableProjectFederation(ctx, replica.ID, "worker")
	require.NoError(t, err)
	_, err = s.ReserveCronOccurrence(ctx, replica.ID, candidate, db.CronReservationOptions{LegacyOwner: true})
	require.ErrorIs(t, err, db.ErrCronReservationPending, "detached replica must not become a new arbitration root")
	// Existing-issue notifications run in adapters, even though the
	// immediate request API accepts only execute actions.
	targetIssue, _, err := s.CreateIssue(ctx, db.CreateIssueParams{ProjectID: second.ID, Title: "Target", Author: "worker"})
	require.NoError(t, err)
	notify, _, err := s.PutCronJob(ctx, db.PutCronJob{ProjectID: second.ID, Name: "Notify", Actor: "worker", Definition: adapterNotifyDefinition(targetIssue.UID)})
	require.NoError(t, err)
	now := time.Now().UTC()
	message := in
	message.RunUID = requestUIDAt(t, now)
	message.JobUID, message.DefinitionEventUID, message.ProjectUID = notify.UID, notify.DefinitionEventUID, second.UID
	notification, err := s.ReserveCronOccurrence(ctx, second.ID, message, db.CronReservationOptions{})
	require.NoError(t, err)
	_, _, err = s.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: p.ID, Actor: "worker", Force: true})
	require.NoError(t, err)
	_, err = s.PurgeProject(ctx, db.PurgeProjectParams{ProjectID: p.ID, Actor: "worker"})
	require.NoError(t, err, "explicit project purge removes root reservations")
	var remaining []db.CronReservationExport
	for row, err := range s.ExportCronReservations(ctx) {
		require.NoError(t, err)
		remaining = append(remaining, row)
	}
	require.Equal(t, []db.CronReservationExport{db.CronReservationExport(notification.Grant)}, remaining)
	return nil
}
