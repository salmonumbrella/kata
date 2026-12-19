package dbtest

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
)

type cronReadGate struct {
	query interface {
		QueryContext(context.Context, string, ...any) (*sql.Rows, error)
		QueryRowContext(context.Context, string, ...any) *sql.Row
	}
	once    sync.Once
	reached chan struct{}
	release chan struct{}
}

func (q *cronReadGate) QueryContext(ctx context.Context, s string, args ...any) (*sql.Rows, error) {
	rows, err := q.query.QueryContext(ctx, s, args...)
	if err == nil {
		q.once.Do(func() {
			close(q.reached)
			select {
			case <-q.release:
			case <-ctx.Done():
			}
		})
	}
	return rows, err
}
func (q *cronReadGate) QueryRowContext(ctx context.Context, s string, args ...any) *sql.Row {
	return q.query.QueryRowContext(ctx, s, args...)
}

// Contract: definition and cutoff are one read snapshot even if resume commits
// while that read is in flight. Each pair is wholly before or wholly after.
func checkCronControlReads(t *testing.T, _ db.Storage, b Backend) error {
	for _, list := range []bool{false, true} {
		t.Run(map[bool]string{false: "show", true: "list"}[list], func(t *testing.T) {
			s := b.Open(t)
			t.Cleanup(func() { require.NoError(t, s.Close()) })
			p, _, job, _ := recurringFixture(t, s, "all")
			def := job.Definition
			def.Enabled = false
			job, _, err := s.PutCronJob(t.Context(), db.PutCronJob{ProjectID: p.ID, UID: job.UID, Name: job.Name, Definition: def, ExpectedEventUID: job.DefinitionEventUID, Actor: "operator"})
			require.NoError(t, err)
			q := &cronReadGate{query: s.(interface {
				QueryContext(context.Context, string, ...any) (*sql.Rows, error)
				QueryRowContext(context.Context, string, ...any) *sql.Row
			}), reached: make(chan struct{}), release: make(chan struct{})}
			reader := db.CronSQL{Query: q}
			type result struct {
				read db.CronJobControlRead
				err  error
			}
			done := make(chan result, 1)
			go func() {
				if list {
					reads, err := reader.JobControlReads(t.Context(), p.ID, false)
					var read db.CronJobControlRead
					if len(reads) > 0 {
						read = reads[0]
					}
					done <- result{read, err}
				} else {
					read, err := reader.JobControlRead(t.Context(), p.ID, job.UID)
					done <- result{read, err}
				}
			}()
			<-q.reached
			other := b.OpenSame(t, s)
			t.Cleanup(func() { require.NoError(t, other.Close()) })
			_, err = other.ResumeCronJob(t.Context(), db.ResumeCronJobIn{ProjectID: p.ID, UID: job.UID, Actor: "operator", ExpectedEventUID: job.DefinitionEventUID, DiscardMissed: true})
			close(q.release)
			require.NoError(t, err)
			got := <-done
			require.NoError(t, got.err)
			require.Equal(t, got.read.Job.Definition.Enabled, got.read.Passover != nil)
			read, err := s.CronJobControlRead(t.Context(), p.ID, job.UID)
			require.NoError(t, err)
			require.True(t, read.Job.Definition.Enabled)
			require.NotNil(t, read.Passover)
			reads, err := s.ListCronJobControlReads(t.Context(), p.ID, false)
			require.NoError(t, err)
			require.Len(t, reads, 1)
			require.Equal(t, read, reads[0])
		})
	}
	return nil
}

// Every read observes one project snapshot. Receipts can arrive on another
// date, and a later edit, pause or prune must not create historical gaps.
func checkCronOccurrenceEvidence(t *testing.T, s db.Storage) error {
	ctx := t.Context()
	p, err := s.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	other, err := s.CreateProject(ctx, "other-project")
	require.NoError(t, err)
	first := time.Date(2025, 6, 1, 10, 0, 0, 0, time.UTC)
	def := cronValidationJob()
	def.Trigger.Cron, def.GraceSeconds = "*/5 * * * *", 60
	makeJob := func(projectID int64, name string) db.CronJob {
		t.Helper()
		job, _, err := s.PutCronJob(ctx, db.PutCronJob{ProjectID: projectID, Name: name, Definition: def, Actor: "operator"})
		require.NoError(t, err)
		// Simulate an existing definition so real observations are recorded
		// well after the scheduled date, independently of the test clock.
		_, err = s.(interface {
			ExecContext(context.Context, string, ...any) (sql.Result, error)
		}).ExecContext(ctx, `UPDATE cron_jobs SET created_at=$1,updated_at=$1 WHERE uid=$2`, first.Add(-time.Hour).Format(time.RFC3339), job.UID)
		require.NoError(t, err)
		return job
	}
	job := makeJob(p.ID, "Check")
	quiet := makeJob(p.ID, "Quiet")
	foreign := makeJob(other.ID, "Other")
	observe := func(job db.CronJob, key string) db.CronRun {
		t.Helper()
		out, err := s.ObserveCronRun(ctx, db.ObserveCronRun{ProjectID: job.ProjectID, UID: mustUID(t), Actor: "worker", JobUID: &job.UID,
			DefinitionEventUID: &job.DefinitionEventUID, OccurrenceKey: &key, Status: "succeeded", Summary: cron.Summary{Version: 1, Trigger: "scheduled"}})
		require.NoError(t, err)
		return out.Run.CronRun
	}
	late := observe(job, "2025-06-01T03:05:00-07:00")
	observe(foreign, "2025-06-01T10:00:00Z")
	ambiguous := makeJob(p.ID, "Opaque")
	observe(ambiguous, "2025-02-30T10:00:00Z")
	observe(ambiguous, "2025-02-01T10:00:00.badZ")
	observe(ambiguous, "2025-02-01T10:00:00+24:00")
	observe(ambiguous, "2025-02-01T10:00:00.0000000001Z")
	q := db.OccurrenceQuery{ProjectID: p.ID, JobUIDs: []string{job.UID},
		Since: first, Until: first.Add(10 * time.Minute), AsOf: late.UpdatedAt.Add(time.Hour)}
	read := func(query db.OccurrenceQuery) []cron.OccurrenceInput {
		t.Helper()
		before, err := s.MaxEventID(ctx)
		require.NoError(t, err)
		read, err := s.ReadOccurrenceEvidence(ctx, query)
		require.NoError(t, err)
		after, err := s.MaxEventID(ctx)
		require.NoError(t, err)
		require.Equal(t, before, after)
		return read
	}
	report := func(job db.CronJob) cron.OccurrenceReport {
		t.Helper()
		single := q
		single.JobUIDs = []string{job.UID}
		inputs := read(single)
		require.Len(t, inputs, 1)
		got, err := cron.CompareOccurrences(inputs[0])
		require.NoError(t, err)
		return got
	}
	wrong := q
	wrong.JobUIDs = []string{foreign.UID}
	require.Empty(t, read(wrong))
	got := report(job)
	require.Equal(t, "complete", got.Coverage)
	require.Len(t, got.Slots, 2)
	require.Equal(t, "unreported", got.Slots[0].State)
	require.Equal(t, late.UID, got.Slots[1].Attempts[0].UID)
	require.Equal(t, late.CreatedAt, got.Slots[1].Attempts[0].RecordedAt)
	require.Nil(t, got.Slots[1].Attempts[0].StartedAt)

	opaque := report(ambiguous)
	require.Equal(t, "unknown", opaque.Slots[0].State)
	require.Contains(t, opaque.Reasons, "ambiguous")
	require.Equal(t, 4, opaque.Unmatched, "malformed keys must reach the exact matcher")

	_, err = s.ObserveCronRun(ctx, db.ObserveCronRun{ProjectID: p.ID, JobUID: &quiet.UID, DefinitionEventUID: &quiet.DefinitionEventUID, UID: mustUID(t), Actor: "worker", Status: "skipped", EndedAt: &first, OccurrenceKey: new(first.Format(time.RFC3339)), Summary: cron.Summary{Version: 1, Message: "reason: " + cron.ReasonOverlapSkipped + "\nprivate details"}})
	require.NoError(t, err)
	skip := report(quiet)
	require.Len(t, skip.Slots[0].Attempts, 1)
	require.Equal(t, cron.ReasonOverlapSkipped, skip.Slots[0].Attempts[0].DropReason)

	ObserveAgedCronRun(t, s, p, job, "worker", first)
	pruned, err := s.PruneCronRuns(ctx, db.PruneCronRuns{ProjectID: p.ID, Actor: "operator", Before: first.Add(time.Hour), Keep: 1})
	require.NoError(t, err)
	require.Equal(t, 1, pruned.Pruned)
	got = report(job)
	require.Contains(t, got.Reasons, "pruned")
	require.Equal(t, "unknown", got.Slots[0].State)
	require.Equal(t, late.UID, got.Slots[1].Attempts[0].UID)
	require.Equal(t, "complete", report(quiet).Coverage, "another job's prune is unrelated")

	changed, _, err := s.PutCronJob(ctx, db.PutCronJob{ProjectID: p.ID, UID: quiet.UID, ExpectedEventUID: quiet.DefinitionEventUID, Name: "Changed", Definition: def, Actor: "operator"})
	require.NoError(t, err)
	got = report(changed)
	require.Empty(t, got.Slots)
	require.Contains(t, got.Reasons, "definition_changed")

	_, err = s.SetCronProjectPause(ctx, db.SetCronProjectPauseIn{ProjectID: p.ID, Actor: "operator", Paused: true})
	require.NoError(t, err)
	require.Contains(t, report(job).Reasons, "project_paused")
	_, err = s.SetCronProjectPause(ctx, db.SetCronProjectPauseIn{ProjectID: p.ID, Actor: "operator"})
	require.NoError(t, err)
	got = report(job)
	require.Empty(t, got.Slots)
	require.Contains(t, got.Reasons, "project_resumed")

	// Disabled spokes still have a replica's incomplete local view, even
	// without a local prune audit event. Retain the observations they have.
	_, err = s.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: other.ID, Role: db.FederationRoleSpoke, Enabled: false, HubURL: "https://daemon.example", HubProjectID: 1, HubProjectUID: mustUID(t), Actor: "worker"})
	require.NoError(t, err)
	q.ProjectID = other.ID
	got = report(foreign)
	require.Contains(t, got.Reasons, "replica")
	require.Equal(t, "reported", got.Slots[0].State)
	require.Equal(t, "unknown", got.Slots[1].State)
	return nil
}

// checkCronOccurrenceLimit pins the per-job candidate budget. Manual requests
// and keys outside the window must not displace a late scheduled observation.
func checkCronOccurrenceLimit(t *testing.T, s db.Storage) error {
	ctx := t.Context()
	p, err := s.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	def := cronValidationJob()
	def.Trigger.Cron = "*/5 * * * *"
	job, _, err := s.PutCronJob(ctx, db.PutCronJob{ProjectID: p.ID, Name: "Busy", Definition: def, Actor: "operator"})
	require.NoError(t, err)
	quiet, _, err := s.PutCronJob(ctx, db.PutCronJob{ProjectID: p.ID, Name: "Quiet", Definition: def, Actor: "operator"})
	require.NoError(t, err)
	first := quiet.UpdatedAt.Truncate(time.Hour).Add(time.Hour)
	query := db.OccurrenceQuery{ProjectID: p.ID, Since: first, Until: first.Add(10 * time.Minute), AsOf: first.Add(time.Hour)}
	key := first.Add(5 * time.Minute).Format(time.RFC3339)
	insert := func(n int, occurrence, summary string) {
		t.Helper()
		args := []any{p.ID, job.UID, job.DefinitionEventUID, occurrence, summary}
		var values []string
		for range n {
			args = append(args, mustUID(t))
			values = append(values, fmt.Sprintf("($1,$2,$3,$4,'worker','succeeded',$5,$%d)", len(args)))
		}
		_, err := s.(interface {
			ExecContext(context.Context, string, ...any) (sql.Result, error)
		}).ExecContext(ctx, `INSERT INTO cron_runs(project_id,job_uid,definition_event_uid,occurrence_key,actor,status,summary_json,uid) VALUES `+strings.Join(values, ","), args...)
		require.NoError(t, err)
	}
	const scheduled = `{"version":1,"trigger":"scheduled"}`
	for range 10 {
		insert(100, key, scheduled)
	}
	read := func() cron.OccurrenceReport {
		t.Helper()
		inputs, err := s.ReadOccurrenceEvidence(ctx, query)
		require.NoError(t, err)
		require.Len(t, inputs, 2)
		require.Equal(t, quiet.UID, inputs[1].JobUID)
		require.Empty(t, inputs[1].Runs)
		require.Empty(t, inputs[1].IncompleteReasons)
		report, err := cron.CompareOccurrences(inputs[0])
		require.NoError(t, err)
		require.Len(t, report.Slots, 2)
		return report
	}
	exact := read()
	require.Equal(t, "complete", exact.Coverage)
	require.Len(t, exact.Slots[1].Attempts, 1000)
	insert(1, "manual:example", `{"version":1}`)
	insert(1, key, `{"version":1,"trigger":"request"}`)
	insert(1, first.Add(-time.Second).In(time.FixedZone("offset", -7*3600)).Format(time.RFC3339), scheduled)
	// Common adapter timestamps carry milliseconds even at whole seconds.
	insert(1, query.Until.Format("2006-01-02T15:04:05.000Z07:00"), scheduled)
	insert(1, first.Add(-time.Nanosecond).In(time.FixedZone("offset", 5*3600+1800)).Format(time.RFC3339Nano), scheduled)
	// RFC 3339 permits numeric offsets beyond the range of the database
	// timestamp parsers. Both are still outside the window after conversion.
	for _, minutes := range []int{15 * 60, -(23*60 + 59)} {
		insert(1, query.Until.In(time.FixedZone("offset", minutes*60)).Format(time.RFC3339), scheduled)
	}
	retained := read()
	require.Equal(t, "complete", retained.Coverage, "unrelated runs must not consume the candidate budget")
	require.Len(t, retained.Slots[1].Attempts, 1000)
	insert(1, key, scheduled)
	limited := read()
	require.Contains(t, limited.Reasons, "candidate_limit")
	require.Equal(t, "unknown", limited.Slots[0].State)
	require.Len(t, limited.Slots[1].Attempts, 1000)

	// Exact subsecond bounds must work before ranking too. Both adjacent
	// instants occupy the same whole second as the 1,001 earlier attempts.
	edge := query
	edge.Since = first.Add(5*time.Minute + time.Nanosecond)
	edge.Until = edge.Since.Add(time.Nanosecond)
	exactKey := strings.TrimSuffix(edge.Since.Format(time.RFC3339Nano), "Z") + "00Z"
	insert(1, exactKey, scheduled)
	insert(1, edge.Until.Format(time.RFC3339Nano), scheduled)
	rows, err := s.ReadOccurrenceEvidence(ctx, edge)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	require.Len(t, rows[0].Runs, 1)
	require.Equal(t, &exactKey, rows[0].Runs[0].OccurrenceKey)
	require.Empty(t, rows[0].IncompleteReasons)

	denied := db.WithAuthorizedProjects(ctx, []string{})
	_, err = s.ReadOccurrenceEvidence(denied, query)
	require.ErrorIs(t, err, db.ErrNotFound)
	// Authenticated reads carry the same write fence as mutations. Taking
	// it would try to update a SQLite row or lock a PostgreSQL row for share.
	allowed := db.WithAuthorizedProjects(ctx, []string{p.UID})
	fence := s.ProjectAccessTransactionFence("reader", []string{p.UID})
	allowed = db.WithProjectAccessTransactionCheck(allowed, func(ctx context.Context, tx db.Transaction, _ string) error {
		return fence(ctx, tx)
	})
	_, err = s.ReadOccurrenceEvidence(allowed, query)
	require.NoError(t, err)
	return nil
}

// Publish a report and a discard cutoff from another connection just after
// the read acquired its project snapshot. Both belong only to the next read.
func checkCronOccurrenceSnapshot(t *testing.T, s db.Storage, b Backend) error {
	ctx := t.Context()
	p, err := s.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	def := cronValidationJob()
	def.Trigger.Cron = "*/5 * * * *"
	job, _, err := s.PutCronJob(ctx, db.PutCronJob{ProjectID: p.ID, Name: "Check", Definition: def, Actor: "operator"})
	require.NoError(t, err)
	other := b.OpenSame(t, s)
	t.Cleanup(func() { require.NoError(t, other.Close()) })
	first := job.UpdatedAt.Truncate(time.Hour).Add(time.Hour)
	query := db.OccurrenceQuery{ProjectID: p.ID, Since: job.UpdatedAt.Add(-time.Minute), Until: first.Add(time.Minute), AsOf: first.Add(time.Hour)}
	id := mustUID(t)
	reader := db.CronSQL{Postgres: b.Name == "postgres"}
	reader.ReadTransact = func(ctx context.Context, read func(*sql.Tx) error) error {
		opts := &sql.TxOptions{ReadOnly: true}
		if reader.Postgres {
			opts.Isolation = sql.LevelRepeatableRead
		}
		tx, err := s.(interface {
			BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error)
		}).BeginTx(ctx, opts)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		var name string
		require.NoError(t, tx.QueryRowContext(ctx, "SELECT name FROM projects WHERE id=$1", p.ID).Scan(&name))
		_, err = other.ObserveCronRun(ctx, db.ObserveCronRun{ProjectID: p.ID, JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID,
			UID: id, Actor: "worker", Status: "succeeded", OccurrenceKey: new(first.Format(time.RFC3339)), Summary: cron.Summary{Version: 1, Trigger: "scheduled"}})
		require.NoError(t, err)
		paused, err := other.SetCronProjectPause(ctx, db.SetCronProjectPauseIn{ProjectID: p.ID, Actor: "operator", Paused: true})
		require.NoError(t, err)
		_, err = other.SetCronProjectPause(ctx, db.SetCronProjectPauseIn{ProjectID: p.ID, Actor: "operator", DiscardMissed: true, ExpectedRevision: &paused.NewRevision})
		require.NoError(t, err)
		return read(tx)
	}
	before, err := reader.ReadOccurrenceEvidence(ctx, query)
	require.NoError(t, err)
	require.Len(t, before, 1)
	require.Nil(t, before[0].Controls.Passover)
	require.Empty(t, before[0].Runs)
	after, err := s.ReadOccurrenceEvidence(ctx, query)
	require.NoError(t, err)
	require.Len(t, after, 1)
	require.NotNil(t, after[0].Controls.Passover)
	require.Len(t, after[0].Runs, 1)
	require.Equal(t, id, after[0].Runs[0].UID)
	report, err := cron.CompareOccurrences(after[0])
	require.NoError(t, err)
	require.Equal(t, "complete", report.Coverage)
	require.Equal(t, after[0].Controls.Passover.Add(time.Nanosecond), report.Since)
	return nil
}
