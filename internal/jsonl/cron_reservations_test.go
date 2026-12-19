package jsonl_test

import (
	"bytes"
	"context"
	"iter"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/db/pgstore/pgstoretest"
	"go.kenn.io/kata/internal/jsonl"
	"go.kenn.io/kata/internal/uid"
)

func TestCronReservationBackups(t *testing.T) {
	ctx := t.Context()
	source := openExportTestDB(t)
	p, err := source.CreateProject(ctx, "owner-project")
	require.NoError(t, err)
	definition := cron.JobDefinition{Version: 1, Kind: "job", Enabled: true, Trigger: cron.Trigger{Kind: "manual"}, Action: cron.Action{Kind: "execute", Prompt: "Review"}, Issue: &cron.IssuePolicy{Kind: "per-run", Title: "Review"}, Overlap: "forbid", Catchup: "skip"}
	job, _, err := source.PutCronJob(ctx, db.PutCronJob{ProjectID: p.ID, Name: "Review", Actor: "worker", Definition: definition})
	require.NoError(t, err)
	run, err := uid.New()
	require.NoError(t, err)
	in := db.CronReservation{ProjectUID: p.UID, JobUID: job.UID, DefinitionEventUID: job.DefinitionEventUID, RunUID: run, OccurrenceKey: "2030-01-02T03:04:05Z", Actor: "worker"}
	result, err := source.ReserveCronOccurrence(ctx, p.ID, in, db.CronReservationOptions{})
	require.NoError(t, err)
	var full, scoped bytes.Buffer
	require.NoError(t, jsonl.Export(ctx, source, &full, jsonl.ExportOptions{IncludeDeleted: true}))
	require.NoError(t, jsonl.Export(ctx, source, &scoped, jsonl.ExportOptions{ProjectID: p.ID, IncludeDeleted: true}))
	require.NotContains(t, scoped.String(), run)
	var legacy bytes.Buffer
	for line := range bytes.Lines(scoped.Bytes()) {
		if !bytes.Contains(line, []byte(db.CronOwnerPrefix)) {
			legacy.Write(line)
		}
	}
	require.Less(t, legacy.Len(), scoped.Len())
	for _, tc := range []struct {
		name string
		data *bytes.Buffer
		opts jsonl.ImportOptions
	}{
		{"owner", &full, jsonl.ImportOptions{}},
		{"postgres owner", &full, jsonl.ImportOptions{}},
		{"scoped", &scoped, jsonl.ImportOptions{}},
		{"new instance", &full, jsonl.ImportOptions{NewInstance: true}},
		{"standalone", &full, jsonl.ImportOptions{AsStandalone: true}},
		{"legacy standalone", &legacy, jsonl.ImportOptions{AsStandalone: true}},
		{"merge", &scoped, jsonl.ImportOptions{MergeProject: true}},
		{"legacy merge", &legacy, jsonl.ImportOptions{MergeProject: true}},
		{"postgres legacy merge", &legacy, jsonl.ImportOptions{MergeProject: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var target db.Storage
			if tc.name == "postgres legacy merge" || tc.name == "postgres owner" {
				dsn, cleanup := pgstoretest.NewDatabase(t, t.Context())
				t.Cleanup(cleanup)
				store, e := pgstore.Open(t.Context(), dsn)
				require.NoError(t, e)
				t.Cleanup(func() { require.NoError(t, store.Close()) })
				target = store
			} else {
				target = openImportTargetDB(t)
			}
			if tc.opts.MergeProject {
				_, err := target.CreateProject(t.Context(), "existing-project")
				require.NoError(t, err)
			}
			require.NoError(t, jsonl.ImportWithOptions(t.Context(), bytes.NewReader(tc.data.Bytes()), target, tc.opts))
			project, err := target.ProjectByUID(t.Context(), p.UID)
			require.NoError(t, err)
			got, err := target.ReserveCronOccurrence(t.Context(), project.ID, in, db.CronReservationOptions{LegacyOwner: true})
			if tc.name == "owner" || tc.name == "postgres owner" {
				require.NoError(t, err)
				require.True(t, got.Replayed)
				require.Equal(t, result.Grant, got.Grant)
			} else {
				require.ErrorIs(t, err, db.ErrCronReservationPending)
			}
		})
	}
}

type scopedReservationStore struct {
	db.Storage
	db.EmbeddingArtifactExporter
}

func (scopedReservationStore) ExportCronReservations(context.Context) iter.Seq2[db.CronReservationExport, error] {
	panic("project export opened the owner reservation ledger")
}

func TestCronReservationHistoryIsolation(t *testing.T) {
	ctx := t.Context()
	store := openExportTestDB(t)
	p, err := store.CreateProject(ctx, "project")
	require.NoError(t, err)
	count := func() int {
		var n int
		require.NoError(t, store.QueryRowContext(ctx, `SELECT count(*) FROM meta`).Scan(&n))
		return n
	}
	before := count()
	_, err = store.ExecContext(ctx, `WITH RECURSIVE grants(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM grants WHERE i<50000)
 INSERT INTO cron_reservations(run_uid,project_id,job_uid,occurrence_key,definition_event_uid,actor,executor_label,authority_instance_uid,created_at)
 SELECT printf('%026d',i),$1,$2,'request:'||printf('%026d',i),$2,'worker','',$3,'2030-01-01T00:00:00Z' FROM grants`, p.ID, p.UID, store.InstanceUID())
	require.NoError(t, err)
	require.Equal(t, before, count(), "event and former identity reads must not scan retained grants in metadata")
	_, err = db.ReadFederationSpokeNames(ctx, store)
	require.NoError(t, err)
	_, err = db.ReadFormerInstanceUIDs(ctx, store)
	require.NoError(t, err)
	var scoped bytes.Buffer
	require.NoError(t, jsonl.Export(ctx, scopedReservationStore{store, store}, &scoped, jsonl.ExportOptions{ProjectID: p.ID}))
	require.Equal(t, 1, bytes.Count(scoped.Bytes(), []byte(db.CronOwnerPrefix)))
	require.NotContains(t, scoped.String(), `"kind":"cron_reservation"`)
	_, _, err = store.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: p.ID, Actor: "worker", Force: true})
	require.NoError(t, err)
	n := 0
	for _, err := range store.ExportCronReservations(ctx) {
		require.NoError(t, err)
		n++
	}
	require.Equal(t, 50000, n, "archived projects retain all reservations")
}
