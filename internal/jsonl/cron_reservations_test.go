package jsonl_test

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/jsonl"
	"go.kenn.io/kata/internal/uid"
)

func TestCronReservationRestore(t *testing.T) {
	ctx := t.Context()
	source := openExportTestDB(t)
	project, err := source.CreateProject(ctx, "example-cron")
	require.NoError(t, err)
	definition := reviewJobDefinition(t)
	definition.Enabled = true
	job, _, err := source.PutCronJob(ctx, db.PutCronJob{ProjectID: project.ID, Name: "Review", Definition: definition, Actor: "worker"})
	require.NoError(t, err)

	run, err := uid.New()
	require.NoError(t, err)
	in := db.CronReservationParams{ProjectID: project.ID, JobUID: job.UID, Actor: "worker", RunUID: run, OccurrenceKey: "request:" + run}
	_, err = source.ReserveCronOccurrence(ctx, in)
	require.NoError(t, err)
	for _, tc := range []struct {
		name    string
		project int64
		opts    jsonl.ImportOptions
	}{
		{"full", 0, jsonl.ImportOptions{}},
		{"new", 0, jsonl.ImportOptions{NewInstance: true}},
		{"standalone", 0, jsonl.ImportOptions{AsStandalone: true}},
		{"legacy", project.ID, jsonl.ImportOptions{}},
		{"project", project.ID, jsonl.ImportOptions{}},
		{"merge", project.ID, jsonl.ImportOptions{MergeProject: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var data bytes.Buffer
			require.NoError(t, jsonl.Export(ctx, source, &data, jsonl.ExportOptions{ProjectID: tc.project, IncludeDeleted: true}))
			if tc.project != 0 {
				require.NotContains(t, data.String(), "cron_reservation.")
			}
			input := data.Bytes()
			if tc.name == "legacy" {
				current := fmt.Appendf(nil, `"key":"export_version","value":"%d"`, db.CurrentSchemaVersion())
				require.Contains(t, data.String(), string(current))
				input = bytes.Replace(input, current, []byte(`"key":"export_version","value":"31"`), 1)
			}
			target := openImportTargetDB(t)
			require.NoError(t, jsonl.ImportWithOptions(ctx, bytes.NewReader(input), target, tc.opts))
			p, err := target.ProjectByName(ctx, project.Name)
			require.NoError(t, err)
			params := in
			params.ProjectID = p.ID
			got, err := target.ReserveCronOccurrence(ctx, params)
			if tc.name == "full" || tc.name == "new" {
				require.NoError(t, err)
				require.True(t, got.Replayed)
				if tc.name != "full" {
					params.OccurrenceKey = "2026-12-25T09:00:00Z"
					_, err = target.ReserveCronOccurrence(ctx, params)
					require.ErrorIs(t, err, db.ErrCronReservationPending)
				}
			} else {
				require.ErrorIs(t, err, db.ErrCronReservationPending)
				if tc.name == "project" {
					live, _, e := target.PutCronJob(ctx, db.PutCronJob{ProjectID: p.ID, Name: "Live", Actor: "worker", Definition: definition})
					require.NoError(t, e)
					params.JobUID = live.UID
					_, e = target.ReserveCronOccurrence(ctx, params)
					require.NoError(t, e)
				}
			}
		})
	}
	var data bytes.Buffer
	require.NoError(t, jsonl.Export(ctx, source, &data, jsonl.ExportOptions{ProjectID: project.ID, IncludeDeleted: true}))
	_, _, err = source.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: project.ID, Actor: "owner", Force: true})
	require.NoError(t, err)
	_, err = source.PurgeProject(ctx, db.PurgeProjectParams{ProjectID: project.ID, Actor: "owner"})
	require.NoError(t, err)
	require.NoError(t, jsonl.ImportWithOptions(ctx, &data, source, jsonl.ImportOptions{MergeProject: true}))
	restored, err := source.ProjectByName(ctx, project.Name)
	require.NoError(t, err)
	in.ProjectID = restored.ID
	_, err = source.ReserveCronOccurrence(ctx, in)
	require.ErrorIs(t, err, db.ErrCronReservationPending)
}

func TestCronReservationOlderForeignEvents(t *testing.T) {
	ctx := t.Context()
	source := openExportTestDB(t)
	foreign, err := source.CreateProject(ctx, "foreign")
	require.NoError(t, err)
	var data bytes.Buffer
	require.NoError(t, jsonl.Export(ctx, source, &data, jsonl.ExportOptions{ProjectID: foreign.ID, IncludeDeleted: true}))
	store := openExportTestDB(t)
	require.NoError(t, jsonl.ImportWithOptions(ctx, &data, store, jsonl.ImportOptions{MergeProject: true}))
	foreign, err = store.ProjectByName(ctx, foreign.Name)
	require.NoError(t, err)
	native, err := store.CreateProject(ctx, "native")
	require.NoError(t, err)
	def := reviewJobDefinition(t)
	def.Enabled = true
	job, _, err := store.PutCronJob(ctx, db.PutCronJob{ProjectID: native.ID, Actor: "worker", Name: "Live", Definition: def})
	require.NoError(t, err)
	run, err := uid.New()
	require.NoError(t, err)
	in := db.CronReservationParams{ProjectID: native.ID, JobUID: job.UID, Actor: "worker", RunUID: run, OccurrenceKey: "request:" + run}
	winner, err := store.ReserveCronOccurrence(ctx, in)
	require.NoError(t, err)
	_, err = store.MergeProjects(ctx, db.MergeProjectsParams{SourceProjectID: foreign.ID, TargetProjectID: native.ID, Actor: "owner"})
	require.NoError(t, err)
	got, err := store.CronReservation(ctx, in)
	require.NoError(t, err)
	require.Equal(t, winner.Winner, got.Winner)
	in.OccurrenceKey = "2026-12-25T09:00:00Z"
	_, err = store.ReserveCronOccurrence(ctx, in)
	require.NoError(t, err)
}
