package crontest

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
)

// recurringWorkflowPush creates an unrelated workflow through a real spoke.
// The native recurring job stays on the owning hub.
func recurringWorkflowPush(t *testing.T, backend dbtest.Backend, project db.Project) (db.CronWorkflow, db.FederationIngestParams) {
	t.Helper()
	ctx := t.Context()
	spoke := backend.Open(t)
	t.Cleanup(func() { require.NoError(t, spoke.Close()) })
	local, err := spoke.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	adopted, err := spoke.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{
		ProjectID: local.ID, HubURL: "https://daemon.example", HubProjectID: project.ID,
		HubProjectUID: project.UID, Actor: "worker", EmptyOnly: true,
	})
	require.NoError(t, err)
	_, err = spoke.EnableFederationPush(ctx, local.ID, adopted.Binding.PushCursorEventID)
	require.NoError(t, err)
	workflow, event, err := spoke.PutCronWorkflow(ctx, db.PutCronWorkflow{
		ProjectID: local.ID, Name: "Independent workflow", Actor: "worker",
		Definition: cron.WorkflowDefinition{Version: 1, Steps: []cron.WorkflowStep{{Key: "inspect", Kind: "command", Command: "git status"}}},
	})
	require.NoError(t, err)
	pending, err := spoke.PendingFederationPushEvents(ctx, local.ID, spoke.InstanceUID(), adopted.Binding.PushCursorEventID, 100)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Equal(t, event.UID, pending[0].UID)
	require.Equal(t, "cron.workflow.created", event.Type)
	return workflow, db.FederationIngestParams{
		ProjectID: project.ID, SpokeInstanceUID: spoke.InstanceUID(), BoundActor: "worker",
		EventFeatures: db.SupportedEventFeatures,
		Events:        []db.FederationIngestEvent{{SourceEventID: event.ID, Event: dbtest.PortableNativeEvent(event)}},
	}
}

// Replaying a workflow must preserve the newer job, including its original
// winning clock and revision, and the next child must receive its template.
func checkRecurringChecklistReplay(t *testing.T, hub db.Storage, backend dbtest.Backend) error {
	ctx := t.Context()
	project, _, original, progress := dbtest.RecurringFixture(t, hub, "all")
	_, err := hub.EnableProjectFederation(ctx, project.ID, "operator")
	require.NoError(t, err)
	steps := []string{"Count", "Reconcile"}
	job, retained := dbtest.ReplaceRecurringChecklist(t, hub, original, steps)
	require.NotEqual(t, original.DefinitionEventUID, job.DefinitionEventUID)
	require.Greater(t, job.Revision, original.Revision)
	workflow, push := recurringWorkflowPush(t, backend, project)
	checkWinner := func() {
		t.Helper()
		actual, err := hub.CronJob(ctx, project.ID, original.UID)
		require.NoError(t, err)
		require.Equal(t, job.UID, actual.UID)
		require.Equal(t, retained.UID, actual.DefinitionEventUID)
		require.Equal(t, job.DefinitionHLC, actual.DefinitionHLC)
		require.Equal(t, job.Revision, actual.Revision)
		require.Equal(t, job.Definition, actual.Definition)
		require.Equal(t, steps, actual.Definition.Issue.Checklist)
		stored, err := hub.EventsByUIDs(ctx, project.ID, []string{retained.UID})
		require.NoError(t, err)
		require.Len(t, stored, 1)
		require.Equal(t, retained.ContentHash, stored[0].ContentHash)
		require.Equal(t, retained.Payload, stored[0].Payload)
	}
	result, err := hub.IngestFederationEvents(ctx, push)
	require.NoError(t, err)
	require.Equal(t, 1, result.Accepted)
	actualWorkflow, err := hub.CronWorkflow(ctx, project.ID, workflow.UID)
	require.NoError(t, err)
	require.Equal(t, workflow.DefinitionEventUID, actualWorkflow.DefinitionEventUID)
	checkWinner()
	retry, err := hub.IngestFederationEvents(ctx, push)
	require.NoError(t, err)
	require.Zero(t, retry.Accepted)
	require.Equal(t, 1, retry.Duplicates)
	checkWinner()
	out, err := hub.DispatchRecurringCron(ctx, db.DispatchRecurringCronIn{
		ProjectID: project.ID, JobUID: job.UID, ExpectedEventUID: retained.UID,
		Now: progress.Anchor.Add(2 * time.Hour),
	})
	require.NoError(t, err)
	require.Len(t, out.Events, 2)
	require.NotNil(t, out.Events[0].IssueUID)
	child, err := hub.IssueByUID(ctx, *out.Events[0].IssueUID, db.IncludeDeletedNo)
	require.NoError(t, err)
	items := recurringChecklistItems(t, child)
	require.Len(t, items, len(steps))
	for i, step := range steps {
		require.Equal(t, step, *items[i].Text)
		require.False(t, *items[i].Done)
	}
	return nil
}

// Model retained history written by a future binary in the isolated fixture.
// The fixture keeps the valid checklist projection so a fallback to the older
// definition is observable independently of the ingest error.
func checkFutureRecurringReplay(t *testing.T, hub db.Storage, backend dbtest.Backend) error {
	ctx := t.Context()
	project, _, original, _ := dbtest.RecurringFixture(t, hub, "all")
	_, err := hub.EnableProjectFederation(ctx, project.ID, "operator")
	require.NoError(t, err)
	job, retained := dbtest.ReplaceRecurringChecklist(t, hub, original, []string{"Count", "Reconcile"})
	workflow, push := recurringWorkflowPush(t, backend, project)
	other, err := hub.CreateProject(ctx, "other-project")
	require.NoError(t, err)
	_, err = hub.EnableProjectFederation(ctx, other.ID, "operator")
	require.NoError(t, err)
	otherWorkflow, otherPush := recurringWorkflowPush(t, backend, other)
	q := hub.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	})
	setHistory := func(event db.RemoteEvent) {
		t.Helper()
		result, err := q.ExecContext(ctx, `UPDATE events SET type=$1,payload=$2,content_hash=$3 WHERE project_id=$4 AND uid=$5`, event.Type, string(event.Payload), event.ContentHash, project.ID, retained.UID)
		require.NoError(t, err)
		changed, err := result.RowsAffected()
		require.NoError(t, err)
		require.EqualValues(t, 1, changed)
	}
	for _, kind := range []string{"cron.job.updated", "cron.job.deleted"} {
		future := dbtest.PortableNativeEvent(retained)
		future.Type = kind
		var body db.CronDefinitionEvent
		require.NoError(t, json.Unmarshal(future.Payload, &body))
		var document map[string]jsontext.Value
		require.NoError(t, json.Unmarshal(body.Definition, &document))
		if document == nil {
			return errors.New("expected a non-null native job definition")
		}
		document["future_policy"] = jsontext.Value(`true`)
		body.Definition = dbtest.MustNativeJSON(t, document)
		if kind == "cron.job.deleted" {
			deleted := body.UpdatedAt
			body.DeletedAt = &deleted
		}
		future.Payload = dbtest.MustNativeJSON(t, body)
		dbtest.ResignNativeEvent(t, &future)
		_, _, err = db.ParseCronDefinitionEvent(db.FoldEvent{
			UID: future.EventUID, ProjectUID: project.UID, Type: kind, Payload: future.Payload,
			OriginInstanceUID: future.OriginInstanceUID, HLCPhysicalMS: future.HLCPhysicalMS, HLCCounter: future.HLCCounter,
		})
		require.NoError(t, err, "the historical envelope must remain valid")
		_, err = cron.DecodeJob(body.Definition)
		require.ErrorContains(t, err, "future_policy")
		setHistory(future)
		before, err := hub.EventsAfter(ctx, db.EventsAfterParams{ProjectID: project.ID, Limit: 100})
		require.NoError(t, err)
		require.Less(t, len(before), 100)
		watermark, err := hub.MaxEventID(ctx)
		require.NoError(t, err)
		_, err = hub.IngestFederationEvents(ctx, push)
		require.ErrorIs(t, err, db.ErrFederationIngestValidation, kind)
		require.ErrorContains(t, err, "unsupported retained cron definition")
		require.ErrorContains(t, err, "future_policy")
		after, err := hub.EventsAfter(ctx, db.EventsAfterParams{ProjectID: project.ID, Limit: 100})
		require.NoError(t, err)
		require.Equal(t, before, after)
		last, err := hub.MaxEventID(ctx)
		require.NoError(t, err)
		require.Equal(t, watermark, last)
		_, err = hub.CronWorkflow(ctx, project.ID, workflow.UID)
		require.ErrorIs(t, err, db.ErrNotFound)
		actual, err := hub.CronJob(ctx, project.ID, job.UID)
		require.NoError(t, err)
		require.Equal(t, job, actual)
	}
	accepted, err := hub.IngestFederationEvents(ctx, otherPush)
	require.NoError(t, err, "another project's retained history must not block replay")
	require.Equal(t, 1, accepted.Accepted)
	visible, err := hub.CronWorkflow(ctx, other.ID, otherWorkflow.UID)
	require.NoError(t, err)
	require.Equal(t, otherWorkflow.DefinitionEventUID, visible.DefinitionEventUID)

	// Restore the original fixture bytes and retry the identical refused push.
	setHistory(dbtest.PortableNativeEvent(retained))
	accepted, err = hub.IngestFederationEvents(ctx, push)
	require.NoError(t, err)
	require.Equal(t, 1, accepted.Accepted)
	visible, err = hub.CronWorkflow(ctx, project.ID, workflow.UID)
	require.NoError(t, err)
	require.Equal(t, workflow.DefinitionEventUID, visible.DefinitionEventUID)
	actual, err := hub.CronJob(ctx, project.ID, job.UID)
	require.NoError(t, err)
	require.Equal(t, job, actual)
	return nil
}
