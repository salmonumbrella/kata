package jsonl_test

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/jsonl"
	"go.kenn.io/kata/internal/uid"
)

func TestCronReservationRestore(t *testing.T) {
	ctx := t.Context()
	source := openExportTestDB(t)
	project, err := source.CreateProject(ctx, "example-cron")
	require.NoError(t, err)
	definition, err := cron.ParseJob([]byte(`{"version":1,"kind":"job","trigger":{"kind":"manual"},"action":{"kind":"execute","prompt":"Review"},"issue":{"kind":"per-run","title":"Review"},"overlap":"forbid","catchup":"skip","secret_refs":{"provider":"review-provider"},"checkout_key":"main"}`))
	require.NoError(t, err)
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
		{"project", project.ID, jsonl.ImportOptions{}},
		{"merge", project.ID, jsonl.ImportOptions{MergeProject: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var data bytes.Buffer
			require.NoError(t, jsonl.Export(ctx, source, &data, jsonl.ExportOptions{ProjectID: tc.project, IncludeDeleted: true}))
			if tc.project != 0 {
				require.NotContains(t, data.String(), "cron_reservation.")
			}
			target := openImportTargetDB(t)
			require.NoError(t, jsonl.ImportWithOptions(ctx, &data, target, tc.opts))
			p, err := target.ProjectByName(ctx, project.Name)
			require.NoError(t, err)
			params := in
			params.ProjectID = p.ID
			got, err := target.ReserveCronOccurrence(ctx, params)
			if tc.name == "full" {
				require.NoError(t, err)
				require.True(t, got.Replayed)
			} else {
				require.ErrorIs(t, err, db.ErrCronReservationPending)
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
