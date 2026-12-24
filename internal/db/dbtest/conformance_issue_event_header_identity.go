package dbtest

import (
	"encoding/json/jsontext"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest/federationtest"
	"go.kenn.io/kata/internal/uid"
)

// headerlessIssueEvents returns issue events that name their issue only in
// the payload: an edit of knownIssueUID naming it as issue_uid, and a creation
// of a new issue naming it as uid. No Kata release writes this shape; every
// writer copies the issue UID into the event header.
func headerlessIssueEvents(t *testing.T, project db.Project, knownIssueUID, actor, origin string) []db.RemoteEvent {
	t.Helper()
	newIssueUID, err := uid.New()
	require.NoError(t, err)
	return []db.RemoteEvent{
		newRemoteEvent(t, project, nil, "issue.updated", actor, origin, 600,
			jsontext.Value(`{"issue_uid":"`+knownIssueUID+`","title":"Header-less edit","updated_at":"2026-05-23T12:01:00.000Z"}`)),
		newRemoteEvent(t, project, nil, "issue.created", actor, origin, 601, federationtest.IssueCreationPayload(newIssueUID, actor)),
	}
}

// checkIssueEventsRequireHeaderIdentity proves that pushed and pulled issue
// events must carry their issue UID in the event header, and that a rejected
// event is not stored.
func checkIssueEventsRequireHeaderIdentity(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "hub-project")
	require.NoError(t, err)
	_, err = store.EnableProjectFederation(ctx, project.ID, "worker")
	require.NoError(t, err)
	origin, err := uid.New()
	require.NoError(t, err)
	issueUID, err := uid.New()
	require.NoError(t, err)
	push := func(sourceEventID int64, event db.RemoteEvent) (db.FederationIngestResult, error) {
		return store.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID: project.ID, SpokeInstanceUID: origin, BoundActor: "worker",
			Events: []db.FederationIngestEvent{{SourceEventID: sourceEventID, Event: event}},
		})
	}

	created := newRemoteEvent(t, project, &issueUID, "issue.created", "worker", origin, 500, federationtest.IssueCreationPayload(issueUID, "worker"))
	result, err := push(1, created)
	require.NoError(t, err)
	require.Equal(t, 1, result.Accepted, "a creation with its issue UID in the header is accepted")

	for _, event := range headerlessIssueEvents(t, project, issueUID, "worker", origin) {
		_, err := push(2, event)
		require.ErrorIs(t, err, db.ErrFederationIngestValidation, "push must reject a header-less %s", event.Type)
		_, err = store.InsertRemoteEvents(ctx, project.ID, []db.RemoteEvent{event})
		require.ErrorIs(t, err, db.ErrFederationIngestValidation, "pull must reject a header-less %s", event.Type)
		_, err = store.EventsByUIDs(ctx, project.ID, []string{event.EventUID})
		require.ErrorIs(t, err, db.ErrNotFound, "a rejected %s must not be stored", event.Type)
	}
	return nil
}

// RunRelayRejectsHeaderlessIssueEvents proves relay acceptance applies the
// same header identity rule as direct federation ingest.
func RunRelayRejectsHeaderlessIssueEvents(t *testing.T, store db.Storage) {
	ctx := t.Context()
	project, peer, offer := federationtest.RelayOffers(t, store, "relay-header-project")
	issueUID, err := uid.New()
	require.NoError(t, err)

	created := newRemoteEvent(t, project, &issueUID, "issue.created", "relay-member", peer, 500, federationtest.IssueCreationPayload(issueUID, "relay-member"))
	_, err = offer(1, created)
	require.NoError(t, err, "a creation with its issue UID in the header is accepted")

	for _, event := range headerlessIssueEvents(t, project, issueUID, "relay-member", peer) {
		_, err = offer(2, event)
		require.ErrorIs(t, err, db.ErrFederationIngestValidation, "relay must reject a header-less %s", event.Type)
		_, err = store.EventsByUIDs(ctx, project.ID, []string{event.EventUID})
		require.ErrorIs(t, err, db.ErrNotFound, "a rejected %s must not be stored", event.Type)
	}
}
