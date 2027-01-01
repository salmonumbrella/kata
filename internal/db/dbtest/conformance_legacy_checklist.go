package dbtest

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func checkLegacyChecklistRecurrence(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "legacy-checklist")
	require.NoError(t, err)
	first, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Review", Author: "scheduler"})
	require.NoError(t, err)
	const legacy = `[{"id":"01ARZ3NDEKTSV4RRFFQ69G5FAV","text":"Review","done":true,"skipped":"false","extra":"keep"},{"id":"01ARZ3NDEKTSV4RRFFQ69G5FAW","text":"Publish","done":false,"skipped":null}]`
	const pending = `[{"id":"01ARZ3NDEKTSV4RRFFQ69G5FAV","text":"Review","done":false,"extra":"keep"},{"id":"01ARZ3NDEKTSV4RRFFQ69G5FAW","text":"Publish","done":false}]`
	const saved = `{"checklist":` + legacy + `,"kind":"review"}`
	q := store.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	})
	_, err = q.ExecContext(ctx, `UPDATE issues SET metadata=$1 WHERE id=$2`, saved, first.ID)
	require.NoError(t, err)
	input := db.CreateRecurrenceIn{
		ProjectID: project.ID, Actor: "scheduler", Rule: "FREQ=WEEKLY", DTStart: "2027-01-04", Timezone: "UTC",
		Template: db.RecurrenceTemplate{Title: "Review", Metadata: jsontext.Value(saved)},
	}
	_, _, err = store.CreateRecurrence(ctx, input)
	require.ErrorIs(t, err, db.ErrInvalidRecurrence)
	input.Template.Metadata = nil
	attached, err := store.CreateRecurrenceForIssue(ctx, db.CreateRecurrenceForIssueIn{IssueID: first.ID, Recurrence: input})
	require.NoError(t, err)
	rec := attached.Recurrence
	_, err = q.ExecContext(ctx, `UPDATE recurrences SET template_metadata=$1 WHERE id=$2`, saved, rec.ID)
	require.NoError(t, err)
	original, err := store.IssueByID(ctx, first.ID)
	require.NoError(t, err)
	require.JSONEq(t, `{"checklist":`+legacy+`,"kind":"review","scheduled_on":"2027-01-04","timezone":"UTC"}`, string(original.Metadata))

	rule := "FREQ=DAILY"
	patched, err := store.PatchRecurrence(ctx, db.PatchRecurrenceIn{
		RecurrenceID: rec.ID, Actor: "scheduler", IfMatchRev: rec.Revision, Update: db.RecurrenceUpdate{Rule: &rule},
	})
	require.NoError(t, err)
	require.True(t, patched.Changed)
	current, err := store.GetRecurrenceByID(ctx, rec.ID)
	require.NoError(t, err)
	require.Equal(t, rule, current.RRule)
	require.JSONEq(t, saved, string(current.TemplateMetadata))
	bad := jsontext.Value(saved)
	_, err = store.PatchRecurrence(ctx, db.PatchRecurrenceIn{
		RecurrenceID: rec.ID, Actor: "scheduler", IfMatchRev: current.Revision, Update: db.RecurrenceUpdate{TemplateMetadata: &bad},
	})
	require.ErrorIs(t, err, db.ErrInvalidRecurrence)

	_, _, changed, err := store.CloseIssueWithEvents(ctx, first.ID, "done", "scheduler", "completed", nil)
	require.NoError(t, err)
	require.True(t, changed)
	closed, err := store.IssueByID(ctx, first.ID)
	require.NoError(t, err)
	require.JSONEq(t, string(original.Metadata), string(closed.Metadata))
	current, err = store.GetRecurrenceByID(ctx, rec.ID)
	require.NoError(t, err)
	require.JSONEq(t, saved, string(current.TemplateMetadata))
	require.NotNil(t, current.LastMaterializedUID)
	require.NotEqual(t, first.UID, *current.LastMaterializedUID)
	next, err := store.IssueByUID(ctx, *current.LastMaterializedUID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.JSONEq(t, `{"checklist":`+pending+`,"kind":"review","scheduled_on":"2027-01-05","timezone":"UTC"}`, string(next.Metadata))
	return nil
}
