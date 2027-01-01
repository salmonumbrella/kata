package crontest

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/metadata"
)

func saveRecurringChecklist(t *testing.T, s db.Storage, job db.CronJob, steps []string) db.CronJob {
	t.Helper()
	saved, _ := dbtest.ReplaceRecurringChecklist(t, s, job, steps)
	return saved
}

func recurringChecklistItems(t *testing.T, child db.Issue) []metadata.ChecklistItem {
	t.Helper()
	var values map[string]jsontext.Value
	require.NoError(t, json.Unmarshal([]byte(child.Metadata), &values))
	require.Contains(t, values, "checklist")
	items, err := metadata.ParseChecklist(values["checklist"])
	require.NoError(t, err)
	return items
}

func editRecurringChecklist(t *testing.T, s db.Storage, issueID int64, action, itemID, text string) {
	t.Helper()
	ctx := t.Context()
	child, err := s.IssueByID(ctx, issueID)
	require.NoError(t, err)
	var values map[string]jsontext.Value
	require.NoError(t, json.Unmarshal([]byte(child.Metadata), &values))
	edit, err := metadata.NewChecklistEdit(action, itemID, text)
	require.NoError(t, err)
	raw, _, err := edit.Apply(values["checklist"])
	require.NoError(t, err)
	_, err = s.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
		IssueID: child.ID, IfMatchRev: &child.Revision, Actor: "operator",
		Patch: map[string]jsontext.Value{"checklist": raw},
	})
	require.NoError(t, err)
}

func checkRecurringChecklistIsolation(t *testing.T, s db.Storage) error {
	ctx := t.Context()
	p, parent, job, progress := dbtest.RecurringFixture(t, s, "all")
	job = saveRecurringChecklist(t, s, job, []string{"Count", "Reconcile"})
	read := func(id int64) []metadata.ChecklistItem {
		t.Helper()
		child, err := s.IssueByID(ctx, id)
		require.NoError(t, err)
		return recurringChecklistItems(t, child)
	}
	deliver := func(hours int) db.Issue {
		t.Helper()
		out, err := s.DispatchRecurringCron(ctx, db.DispatchRecurringCronIn{
			ProjectID: p.ID, JobUID: job.UID, ExpectedEventUID: job.DefinitionEventUID,
			Now: progress.Anchor.Add(time.Duration(hours) * time.Hour),
		})
		require.NoError(t, err)
		require.Len(t, out.Events, 2)
		child, err := s.IssueByUID(ctx, *out.Events[0].IssueUID, db.IncludeDeletedNo)
		require.NoError(t, err)
		return child
	}
	first := deliver(2)
	original := read(first.ID)
	require.Len(t, original, 2)
	editRecurringChecklist(t, s, first.ID, "done", original[0].ID, "")
	editRecurringChecklist(t, s, first.ID, "rename", original[1].ID, "Investigate")
	editRecurringChecklist(t, s, first.ID, "add", "", "Follow up")
	edited := read(first.ID)
	require.Len(t, edited, 3)
	require.True(t, *edited[0].Done)
	require.Equal(t, "Investigate", *edited[1].Text)
	require.Equal(t, "Follow up", *edited[2].Text)
	second := deliver(4)
	fresh := read(second.ID)
	require.Len(t, fresh, 2)
	seen := map[string]bool{}
	for _, item := range edited {
		seen[item.ID] = true
	}
	for i, text := range []string{"Count", "Reconcile"} {
		require.Equal(t, text, *fresh[i].Text)
		require.False(t, *fresh[i].Done)
		require.False(t, seen[fresh[i].ID])
		seen[fresh[i].ID] = true
	}
	saved, err := s.CronJob(ctx, p.ID, job.UID)
	require.NoError(t, err)
	require.Equal(t, []string{"Count", "Reconcile"}, saved.Definition.Issue.Checklist)
	parent, err = s.IssueByID(ctx, parent.ID)
	require.NoError(t, err)
	var parentValues map[string]jsontext.Value
	require.NoError(t, json.Unmarshal([]byte(parent.Metadata), &parentValues))
	require.NotContains(t, parentValues, "checklist")
	stale := job.DefinitionEventUID
	job = saveRecurringChecklist(t, s, job, []string{"New procedure"})
	before, err := s.MaxEventID(ctx)
	require.NoError(t, err)
	out, err := s.DispatchRecurringCron(ctx, db.DispatchRecurringCronIn{
		ProjectID: p.ID, JobUID: job.UID, ExpectedEventUID: stale,
		Now: progress.Anchor.Add(6 * time.Hour),
	})
	require.NoError(t, err)
	require.Empty(t, out.Events)
	after, err := s.MaxEventID(ctx)
	require.NoError(t, err)
	require.Equal(t, before, after)
	third := deliver(6)
	updated := read(third.ID)
	require.Len(t, updated, 1)
	require.Equal(t, "New procedure", *updated[0].Text)
	require.False(t, *updated[0].Done)
	require.False(t, seen[updated[0].ID])
	require.Equal(t, edited, read(first.ID))
	require.Equal(t, fresh, read(second.ID))
	job = saveRecurringChecklist(t, s, job, nil)
	fourth := deliver(8)
	var without map[string]jsontext.Value
	require.NoError(t, json.Unmarshal([]byte(fourth.Metadata), &without))
	require.NotContains(t, without, "checklist")
	require.Equal(t, edited, read(first.ID))
	require.Equal(t, fresh, read(second.ID))
	require.Equal(t, updated, read(third.ID))
	return nil
}

func checkRecurringChecklistFederation(t *testing.T, s db.Storage, b dbtest.Backend) error {
	ctx := t.Context()
	p, _, job, _ := dbtest.RecurringFixture(t, s, "all")
	binding, err := s.EnableProjectFederation(ctx, p.ID, "operator")
	require.NoError(t, err)
	const feature = db.CronRecurringChecklistEventFeature
	old := strings.Replace(db.SupportedEventFeatures, feature, "", 1)
	read := func(features string) (db.FederationReadResult, error) {
		return s.ReadFederation(ctx, db.FederationReadParams{ProjectID: p.ID, Metadata: true, Features: features})
	}
	_, err = read(old)
	require.NoError(t, err, "warm the native feature cache")
	put := func(steps []string, deleted bool) db.Event {
		t.Helper()
		job.Definition.Issue.Checklist = steps
		var events []db.Event
		job, events, err = s.PutCronJob(ctx, db.PutCronJob{
			ProjectID: p.ID, UID: job.UID, Name: job.Name, Definition: job.Definition,
			Actor: "operator", ExpectedEventUID: job.DefinitionEventUID, Deleted: deleted,
		})
		require.NoError(t, err)
		require.NotEmpty(t, events)
		return events[0]
	}
	steps := []string{"Count", "Reconcile"}
	job.Definition.Enabled = false
	first := put(steps, false)
	q := s.(dbtest.RecurringProbeQuerier)
	checkProjection := func() {
		t.Helper()
		before, err := s.MaxEventID(ctx)
		require.NoError(t, err)
		_, err = read(old)
		require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
		current, err := read(db.SupportedEventFeatures)
		require.NoError(t, err)
		require.Contains(t, current.RequiredFeatures, feature)
		require.ErrorIs(t, db.RequireProjectEventFeatures(db.WithRelayPeerEventFeatures(ctx, old), q, p.UID, b.Name == "postgres"), db.ErrUnsupportedEventFeatures)
		after, err := s.MaxEventID(ctx)
		require.NoError(t, err)
		require.Equal(t, before, after)
	}
	checkProjection()
	put(steps, true)
	checkProjection()
	put(steps, false)
	put(nil, false)
	current, err := db.ProjectRequiredEventFeatures(ctx, q, p.UID, b.Name == "postgres")
	require.NoError(t, err)
	require.NotContains(t, current, feature)
	// Only retained history still carries the template.
	_, err = read(old)
	require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
	_, err = read(db.SupportedEventFeatures)
	require.NoError(t, err)
	_, err = s.ReadFederation(ctx, db.FederationReadParams{ProjectID: p.ID, Features: old, AfterID: first.ID - 1, Limit: 1})
	require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
	page, err := s.ReadFederation(ctx, db.FederationReadParams{ProjectID: p.ID, Features: db.SupportedEventFeatures, AfterID: binding.ReplayHorizonEventID - 1, Limit: 100})
	require.NoError(t, err)
	require.Contains(t, page.RequiredFeatures, feature)
	return nil
}

func checkRetainedChecklistAdoptionRefusal(t *testing.T, s db.Storage) error {
	ctx := t.Context()
	p, parent, job, _ := dbtest.RecurringFixture(t, s, "latest")
	job = saveRecurringChecklist(t, s, job, []string{"Count", "Reconcile"})
	// Simulate a retained-only definition after restoring partial projection rows.
	// These are synthetic test fixtures, not production repair operations.
	q := s.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	})
	_, err := q.ExecContext(ctx, `DELETE FROM cron_jobs WHERE project_id=$1`, p.ID)
	require.NoError(t, err)
	_, err = q.ExecContext(ctx, `UPDATE issues SET metadata='{}' WHERE id=$1`, parent.ID)
	require.NoError(t, err)
	_, err = s.CronJob(ctx, p.ID, job.UID)
	require.ErrorIs(t, err, db.ErrNotFound)
	before, err := s.MaxEventID(ctx)
	require.NoError(t, err)
	_, err = s.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{
		ProjectID: p.ID, HubURL: "https://daemon.example", HubProjectID: 1,
		HubProjectUID: "01ARZ3NDEKTSV4RRFFQ69G5FAB", ReplayHorizonEventID: 1,
		Actor: "operator", HubEventFeatures: db.SupportedEventFeatures,
	})
	require.ErrorIs(t, err, db.ErrFederatedSpokeUnsupported)
	after, err := s.MaxEventID(ctx)
	require.NoError(t, err)
	require.Equal(t, before, after)
	retained, err := s.ProjectByID(ctx, p.ID)
	require.NoError(t, err)
	require.Equal(t, p.UID, retained.UID)
	_, err = s.FederationBindingByProject(ctx, p.ID)
	require.ErrorIs(t, err, db.ErrNotFound)
	return nil
}
