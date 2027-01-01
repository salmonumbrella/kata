package federationtest

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/metadata"
	"go.kenn.io/kata/internal/uid"
)

const checklistSkipID = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
const checklistPending = `[{"id":"` + checklistSkipID + `","text":"Review","done":false}]`
const checklistSkipped = `[{"id":"` + checklistSkipID + `","text":"Review","done":false,"skipped":true}]`

func checkChecklistSkipCompatibility(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "checklist-project")
	require.NoError(t, err)
	_, err = store.EnableProjectFederation(ctx, project.ID, "worker")
	require.NoError(t, err)
	const tick = `[{"id":"` + checklistSkipID + `","text":"Review","done":true}]`
	const invalid = `[{"id":"` + checklistSkipID + `","text":"Review","done":true,"skipped":true}]`
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "Review", Author: "worker",
		Metadata: map[string]jsontext.Value{"checklist": jsontext.Value(checklistSkipped), "other": jsontext.Value(`{"keep":true}`)},
	})
	require.NoError(t, err)
	before, err := store.MaxEventID(ctx)
	require.NoError(t, err)
	patch := func(raw string) (db.PatchIssueMetadataOut, error) {
		return store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
			IssueID: issue.ID, Actor: "worker", IfMatchRev: &issue.Revision,
			Patch: map[string]jsontext.Value{"checklist": jsontext.Value(raw)},
		})
	}
	same, err := patch(checklistSkipped)
	require.NoError(t, err)
	require.False(t, same.Changed)
	require.Equal(t, issue.Revision, same.NewRevision)
	// An older native client preserves the unknown flag when ticking the item.
	_, err = patch(invalid)
	require.ErrorIs(t, err, metadata.ErrInvalidValue)
	old := strings.ReplaceAll(db.SupportedEventFeatures, ","+db.ChecklistSkipEventFeature, "")
	origin, err := uid.New()
	require.NoError(t, err)
	ingest := func(from, to, features string) error {
		event := dbtest.NewRemoteEvent(t, project, &issue.UID, "issue.metadata_updated", "worker", origin, 9_000_000_000_000,
			jsontext.Value(`{"diff":{"checklist":{"from":`+from+`,"to":`+to+`}}}`))
		_, err := store.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID: project.ID, SpokeInstanceUID: origin, BoundActor: "worker", EventFeatures: features,
			Events: []db.FederationIngestEvent{{SourceEventID: 1, Event: event}},
		})
		return err
	}
	// Neither side of this stale replacement mentions the current skip.
	require.ErrorIs(t, ingest(checklistPending, tick, old), db.ErrUnsupportedEventFeatures)
	require.ErrorIs(t, ingest(checklistSkipped, invalid, db.SupportedEventFeatures), db.ErrFederationIngestValidation)
	for _, value := range []string{`"false"`, `"true"`, `null`, `1`, `{}`, `[]`} {
		malformed := strings.Replace(checklistSkipped, `"skipped":true`, `"skipped":`+value, 1)
		require.ErrorIs(t, ingest(checklistPending, malformed, db.SupportedEventFeatures), db.ErrFederationIngestValidation, value)
	}
	// Even an explicit false requires a valid checklist item.
	const missingDone = `[{"id":"` + checklistSkipID + `","text":"Review","skipped":false}]`
	require.ErrorIs(t, ingest(checklistPending, missingDone, db.SupportedEventFeatures), db.ErrFederationIngestValidation)
	current, err := store.IssueByID(ctx, issue.ID)
	require.NoError(t, err)
	require.Equal(t, issue.Revision, current.Revision)
	require.JSONEq(t, string(issue.Metadata), string(current.Metadata))
	after, err := store.MaxEventID(ctx)
	require.NoError(t, err)
	require.Equal(t, before, after)
	reopened, err := patch(checklistPending)
	require.NoError(t, err)
	require.True(t, reopened.Changed)
	require.JSONEq(t, `{"checklist":`+checklistPending+`,"other":{"keep":true}}`, string(reopened.Issue.Metadata))
	_, err = store.ReadFederation(ctx, db.FederationReadParams{ProjectID: project.ID, Metadata: true, Features: old})
	require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
	page := db.FederationReadParams{ProjectID: project.ID, Features: old, AfterID: reopened.Event.ID - 1, Limit: 1}
	_, err = store.ReadFederation(ctx, page)
	require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
	page.Features = db.SupportedEventFeatures
	got, err := store.ReadFederation(ctx, page)
	require.NoError(t, err)
	require.Equal(t, reopened.Event.ID, got.NextAfterID)
	require.Contains(t, got.RequiredFeatures, db.ChecklistSkipEventFeature)
	page.AfterID = got.NextAfterID
	page.Features = old
	quiet, err := store.ReadFederation(ctx, page)
	require.NoError(t, err)
	require.Empty(t, quiet.Events)
	// A valid false is ordinary pending state and needs no skip capability.
	explicitFalse := strings.Replace(checklistSkipped, `"skipped":true`, `"skipped":false`, 1)
	require.NoError(t, ingest(checklistPending, explicitFalse, old))
	return nil
}

func checkChecklistSkipLegacyRepair(t *testing.T, store db.Storage) error {
	const textFalse = `[{"id":"` + checklistSkipID + `","text":"Review","done":false,"skipped":"false"}]`
	const textTrue = `[{"id":"` + checklistSkipID + `","text":"Review","done":false,"skipped":"true"}]`
	for _, tc := range []struct{ name, first, second, repairFrom string }{
		{"string-then-string", textFalse, textTrue, textTrue},
		{"boolean-then-string", checklistSkipped, textFalse, textFalse},
		{"string-then-string-stale-repair", textFalse, textTrue, textFalse},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			project, err := store.CreateProject(ctx, tc.name)
			require.NoError(t, err)
			_, err = store.EnableProjectFederation(ctx, project.ID, "worker")
			require.NoError(t, err)
			issue, created, err := store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: project.ID, Title: "Review", Author: "worker",
				Metadata: map[string]jsontext.Value{"checklist": jsontext.Value(checklistPending)},
			})
			require.NoError(t, err)
			other, err := uid.New()
			require.NoError(t, err)
			// Seed retained events directly. Both writers edited the same pending item.
			seed := func(offset, revision int64, origin, from, to string) db.RemoteEvent {
				t.Helper()
				payload, err := db.MarshalIssueMetadataUpdatePayload(map[string]metadata.KeyDiff{
					"checklist": {From: jsontext.Value(from), To: jsontext.Value(to)},
				}, revision, created.CreatedAt.UTC().Format(db.EventTimestampFormat))
				require.NoError(t, err)
				event := dbtest.NewRemoteEvent(t, project, &issue.UID, "issue.metadata_updated", "worker",
					origin, created.HLCPhysicalMS+offset, payload)
				inserted, err := store.InsertRemoteEvent(ctx, project.ID, event)
				require.NoError(t, err)
				require.True(t, inserted)
				return event
			}
			check := func(want string) {
				t.Helper()
				got, err := store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				require.JSONEq(t, `{"checklist":`+want+`}`, string(got.Metadata))
			}
			a := seed(1, issue.Revision+1, created.OriginInstanceUID, checklistPending, tc.first)
			b := seed(2, issue.Revision+1, other, checklistPending, tc.second)
			require.NoError(t, db.MaterializeFederatedEvents(ctx, store, project.ID, []string{a.EventUID, b.EventUID}))
			check(tc.second)
			repair := seed(3, issue.Revision+2, created.OriginInstanceUID, tc.repairFrom, checklistPending)
			require.NoError(t, db.MaterializeFederatedEvents(ctx, store, project.ID, []string{repair.EventUID}))
			check(checklistPending)
			require.NoError(t, store.MaterializeFederatedProject(ctx, project.ID))
			check(checklistPending)
			stored, err := store.EventsByUIDs(ctx, project.ID, []string{a.EventUID, b.EventUID, repair.EventUID})
			require.NoError(t, err)
			require.Len(t, stored, 3)
			for i, event := range []db.RemoteEvent{a, b, repair} {
				require.Equal(t, event.ContentHash, stored[i].ContentHash)
				require.Equal(t, string(event.Payload), stored[i].Payload)
			}
		})
	}
	return nil
}

func checkChecklistSkipMovedHistory(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	from, err := store.CreateProject(ctx, "history-source")
	require.NoError(t, err)
	to, err := store.CreateProject(ctx, "history-destination")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: from.ID, Title: "Review", Author: "worker",
		Metadata: map[string]jsontext.Value{"checklist": jsontext.Value(checklistSkipped)},
	})
	require.NoError(t, err)
	reopened, err := store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
		IssueID: issue.ID, Actor: "worker", IfMatchRev: &issue.Revision,
		Patch: map[string]jsontext.Value{"checklist": jsontext.Value(checklistPending)},
	})
	require.NoError(t, err)
	for _, project := range []db.Project{from, to} {
		binding, err := store.EnableProjectFederation(ctx, project.ID, "worker")
		require.NoError(t, err)
		require.Greater(t, binding.ReplayHorizonEventID, reopened.Event.ID)
	}
	_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID: issue.ID, FromProjectID: from.ID, ToProjectID: to.ID,
		IfMatchRev: reopened.NewRevision, Actor: "worker",
	})
	require.NoError(t, err)
	old := strings.ReplaceAll(db.SupportedEventFeatures, ","+db.ChecklistSkipEventFeature, "")
	metadata := db.FederationReadParams{ProjectID: from.ID, Metadata: true, Features: old}
	_, err = store.ReadFederation(ctx, metadata)
	require.NoError(t, err)
	history := db.FederationReadParams{ProjectID: from.ID, IssueUID: issue.UID, Features: old, Limit: 100}
	_, err = store.ReadFederation(ctx, history)
	require.ErrorIs(t, err, db.ErrNotFound)
	metadata.ProjectID = to.ID
	_, err = store.ReadFederation(ctx, metadata)
	require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
	require.ErrorContains(t, err, db.ChecklistSkipEventFeature)
	history.ProjectID = to.ID
	_, err = store.ReadFederation(ctx, history)
	require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
	history.Features = db.SupportedEventFeatures
	page, err := store.ReadFederation(ctx, history)
	require.NoError(t, err)
	require.Contains(t, page.RequiredFeatures, db.ChecklistSkipEventFeature)
	metadata.Features = db.SupportedEventFeatures
	_, err = store.ReadFederation(ctx, metadata)
	require.NoError(t, err)
	return nil
}

func checkChecklistSkipMove(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	from, err := store.CreateProject(ctx, "checklist-move-source")
	require.NoError(t, err)
	to, err := store.CreateProject(ctx, "checklist-move-target")
	require.NoError(t, err)
	bindRejoinSpokes(t, store, from, to)
	issue := createHubIssue(t, store, from)
	q := store.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	})
	// Simulate a projection written when skipped was an opaque extension.
	for _, value := range []string{`"false"`, `null`, `1`, `{}`, `[]`} {
		malformed := strings.Replace(checklistSkipped, `"skipped":true`, `"skipped":`+value, 1)
		saved := `{"checklist":` + malformed + `,"other":{"keep":true}}`
		_, err = q.ExecContext(ctx, `UPDATE issues SET metadata=$1 WHERE id=$2`, saved, issue.ID)
		require.NoError(t, err)
		before, err := store.IssueByID(ctx, issue.ID)
		require.NoError(t, err)
		cursor, err := store.MaxEventID(ctx)
		require.NoError(t, err)
		for _, preview := range []bool{true, false} {
			_, err := store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
				IssueID: issue.ID, FromProjectID: from.ID, ToProjectID: to.ID,
				IfMatchRev: before.Revision, Actor: "new-actor", DryRun: preview,
			})
			require.ErrorIs(t, err, metadata.ErrInvalidValue, value)
			require.ErrorContains(t, err, "repair the checklist")
			after, err := store.IssueByID(ctx, issue.ID)
			require.NoError(t, err)
			require.Equal(t, before, after)
			afterCursor, err := store.MaxEventID(ctx)
			require.NoError(t, err)
			require.Equal(t, cursor, afterCursor)
		}
	}
	repaired, err := store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
		IssueID: issue.ID, Actor: "new-actor", IfMatchRev: &issue.Revision,
		Patch: map[string]jsontext.Value{"checklist": jsontext.Value(checklistSkipped)},
	})
	require.NoError(t, err)
	requireRejoinMove(t, store, repaired.Issue, from, to, nil)
	moved, err := store.IssueByID(ctx, issue.ID)
	require.NoError(t, err)
	require.Equal(t, to.ID, moved.ProjectID)
	require.JSONEq(t, `{"checklist":`+checklistSkipped+`,"other":{"keep":true}}`, string(moved.Metadata))
	return nil
}

func checkChecklistSkipAdoption(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "adoption-project")
	require.NoError(t, err)
	_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "Review", Author: "worker",
		Metadata: map[string]jsontext.Value{"checklist": jsontext.Value(checklistSkipped)},
	})
	require.NoError(t, err)
	legacy, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "Legacy review", Author: "worker",
		Metadata: map[string]jsontext.Value{"checklist": jsontext.Value(checklistPending)},
	})
	require.NoError(t, err)
	hubUID, err := uid.New()
	require.NoError(t, err)
	params := db.AdoptProjectIntoFederationParams{
		ProjectID: project.ID, HubURL: "https://daemon.example", HubProjectID: 1,
		HubProjectUID: hubUID, Actor: "worker",
		HubEventFeatures: strings.ReplaceAll(db.SupportedEventFeatures, ","+db.ChecklistSkipEventFeature, ""),
	}
	before, err := store.EventsAfter(ctx, db.EventsAfterParams{ProjectID: project.ID, Limit: 100})
	require.NoError(t, err)
	cursor, err := store.MaxEventID(ctx)
	require.NoError(t, err)
	_, err = store.AdoptProjectIntoFederation(ctx, params)
	require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
	require.ErrorContains(t, err, db.ChecklistSkipEventFeature)
	current, err := store.ProjectByID(ctx, project.ID)
	require.NoError(t, err)
	require.Equal(t, project.UID, current.UID)
	_, err = store.FederationBindingByProject(ctx, project.ID)
	require.ErrorIs(t, err, db.ErrNotFound)
	after, err := store.EventsAfter(ctx, db.EventsAfterParams{ProjectID: project.ID, Limit: 100})
	require.NoError(t, err)
	require.Equal(t, before, after)
	afterCursor, err := store.MaxEventID(ctx)
	require.NoError(t, err)
	require.Equal(t, cursor, afterCursor)
	params.HubEventFeatures = db.SupportedEventFeatures
	q := store.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
		BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error)
	})
	// Older versions accepted skipped as an opaque extension. The valid skip
	// on the other issue must not end the adoption scan prematurely.
	for _, value := range []string{`"false"`, `null`, `1`, `{}`, `[]`} {
		malformed := strings.Replace(checklistSkipped, `"skipped":true`, `"skipped":`+value, 1)
		_, err = q.ExecContext(ctx, `UPDATE issues SET metadata=$1 WHERE id=$2`, `{"checklist":`+malformed+`}`, legacy.ID)
		require.NoError(t, err)
		tx, err := q.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		require.NoError(t, err)
		_, scanErr := db.AdoptionChecklistFeature(ctx, tx, project.ID)
		require.NoError(t, tx.Rollback())
		require.ErrorIs(t, scanErr, db.ErrFederationIngestValidation, value)
		_, err = store.AdoptProjectIntoFederation(ctx, params)
		require.ErrorIs(t, err, db.ErrFederationIngestValidation, value)
		current, err := store.ProjectByID(ctx, project.ID)
		require.NoError(t, err)
		require.Equal(t, project.UID, current.UID)
		_, err = store.FederationBindingByProject(ctx, project.ID)
		require.ErrorIs(t, err, db.ErrNotFound)
		after, err := store.EventsAfter(ctx, db.EventsAfterParams{ProjectID: project.ID, Limit: 100})
		require.NoError(t, err)
		require.Equal(t, before, after)
		afterCursor, err := store.MaxEventID(ctx)
		require.NoError(t, err)
		require.Equal(t, cursor, afterCursor)
	}
	_, err = q.ExecContext(ctx, `UPDATE issues SET metadata=$1 WHERE id=$2`, `{"checklist":`+checklistPending+`}`, legacy.ID)
	require.NoError(t, err)
	adopted, err := store.AdoptProjectIntoFederation(ctx, params)
	require.NoError(t, err)
	require.Equal(t, hubUID, adopted.Project.UID)
	return nil
}
