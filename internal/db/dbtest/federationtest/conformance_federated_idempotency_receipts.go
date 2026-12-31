package federationtest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
)

// Receipts pulled by another spoke have stable issue UIDs, not sender-local
// row IDs. Replaying a keyed mutation must recover the local issue/comment
// while retaining the exact original fingerprint and event.
func checkFederatedIdempotencyReceipts(t *testing.T, hub db.Storage, backend dbtest.Backend) error {
	ctx := t.Context()
	project, err := hub.CreateProject(ctx, "receipt-hub")
	require.NoError(t, err)
	_, err = hub.EnableProjectFederation(ctx, project.ID, "worker")
	require.NoError(t, err)
	newSpoke := func(name string) (db.Storage, db.Project) {
		spoke := backend.Open(t)
		t.Cleanup(func() { require.NoError(t, spoke.Close()) })
		local, err := spoke.CreateProjectWithUID(ctx, name, project.UID)
		require.NoError(t, err)
		_, err = spoke.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: local.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true, PushEnabled: true, Actor: "worker"})
		require.NoError(t, err)
		return spoke, local
	}
	source, sourceProject := newSpoke("receipt-source")
	receiver, receiverProject := newSpoke("receipt-receiver")

	// Reserve the source issue's short-ID suffix on the receiver, and force
	// distinct local row IDs by creating an unrelated receiver issue first.
	unrelated, err := receiver.CreateProject(ctx, "receipt-unrelated")
	require.NoError(t, err)
	_, _, err = receiver.CreateIssue(ctx, db.CreateIssueParams{ProjectID: unrelated.ID, Title: "Unrelated", Author: "worker"})
	require.NoError(t, err)
	blocker, _, err := receiver.CreateIssue(ctx, db.CreateIssueParams{ProjectID: receiverProject.ID, UID: "01ARZ3NDEKTSV4RRFFQ69BAA11", Title: "Suffix collision", Author: "worker"})
	require.NoError(t, err)
	since := time.Now().Add(-time.Minute)
	issue, created, err := source.CreateIssue(ctx, db.CreateIssueParams{ProjectID: sourceProject.ID, UID: "01ARZ3NDEKTSV4RRFFQ69AAA11", Title: "Nightly report", Author: "worker", IdempotencyKey: "create-key", IdempotencyFingerprint: "create-fingerprint"})
	require.NoError(t, err)
	require.Equal(t, issue.ShortID, blocker.ShortID)
	comment, commented, err := source.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "worker", Body: "Finished", IdempotencyKey: "comment-key", IdempotencyFingerprint: "comment-fingerprint"})
	require.NoError(t, err)
	_, closeEvents, changed, err := source.CloseIssueGuarded(ctx, db.CloseIssueParams{IssueID: issue.ID, ExpectedProjectID: sourceProject.ID, Reason: "wontfix", Actor: "worker", Message: "Report no longer needed.", IdempotencyKey: "close-key", IdempotencyFingerprint: "close-fingerprint"})
	require.NoError(t, err)
	require.True(t, changed)
	require.NotEmpty(t, closeEvents)
	require.Equal(t, "issue.closed", closeEvents[0].Type)
	history := append([]db.Event{created, commented}, closeEvents...)
	var batch []db.FederationIngestEvent
	for _, event := range history {
		batch = append(batch, db.FederationIngestEvent{SourceEventID: event.ID, Event: dbtest.RemoteMoveEvent(event)})
	}
	pushed, err := hub.IngestFederationEvents(ctx, db.FederationIngestParams{ProjectID: project.ID, SpokeInstanceUID: source.InstanceUID(), BoundActor: "worker", EventFeatures: db.SupportedEventFeatures, Events: batch})
	require.NoError(t, err)
	require.Equal(t, len(batch), pushed.Accepted)
	page, err := hub.ReadFederation(ctx, db.FederationReadParams{ProjectID: project.ID, Limit: 100, Features: db.SupportedEventFeatures})
	require.NoError(t, err)
	var pulled []db.RemoteEvent
	for _, event := range page.Events {
		pulled = append(pulled, dbtest.RemoteMoveEvent(event))
	}
	_, err = receiver.InsertRemoteEvents(ctx, receiverProject.ID, pulled)
	require.NoError(t, err)
	require.NoError(t, receiver.MaterializeFederatedProject(ctx, receiverProject.ID))
	local, err := receiver.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, "closed", local.Status)
	require.Equal(t, receiverProject.ID, local.ProjectID)
	require.NotEqual(t, issue.ID, local.ID)
	require.NotEqual(t, issue.ShortID, local.ShortID)
	before, err := receiver.MaxEventID(ctx)
	require.NoError(t, err)
	checkReceipt := func(receipt *db.IdempotencyMatch, origin db.Event, fingerprint string) {
		t.Helper()
		require.NotNil(t, receipt)
		require.Equal(t, local.ID, receipt.IssueID)
		require.Equal(t, local.UID, receipt.IssueUID)
		require.Equal(t, local.ShortID, receipt.IssueShortID)
		require.Equal(t, fingerprint, receipt.Fingerprint)
		require.Equal(t, origin.UID, receipt.Event.UID)
		require.Equal(t, origin.ContentHash, receipt.Event.ContentHash)
		require.Equal(t, origin.Payload, receipt.Event.Payload)
	}
	receipt, err := receiver.LookupIdempotency(ctx, receiverProject.ID, "create-key", since)
	require.NoError(t, err)
	checkReceipt(receipt, created, "create-fingerprint")
	for _, tc := range []struct {
		eventType, key, fingerprint string
		origin                      db.Event
	}{
		{"issue.created", "create-key", "create-fingerprint", created},
		{"issue.closed", "close-key", "close-fingerprint", closeEvents[0]},
	} {
		receipt, err := receiver.LookupIssueMutationIdempotency(ctx, receiverProject.ID, tc.eventType, tc.key, since)
		require.NoError(t, err)
		checkReceipt(receipt, tc.origin, tc.fingerprint)
		receipt, err = receiver.LookupIssueMutationIdempotencyByIssue(ctx, issue.UID, tc.eventType, tc.key, since)
		require.NoError(t, err)
		checkReceipt(receipt, tc.origin, tc.fingerprint)
		missing, err := receiver.LookupIssueMutationIdempotency(ctx, unrelated.ID, tc.eventType, tc.key, since)
		require.NoError(t, err)
		require.Nil(t, missing)
		missing, err = receiver.LookupIssueMutationIdempotencyByIssue(ctx, blocker.UID, tc.eventType, tc.key, since)
		require.NoError(t, err)
		require.Nil(t, missing)
		missing, err = receiver.LookupIssueMutationIdempotency(ctx, receiverProject.ID, tc.eventType, tc.key, time.Now().Add(time.Minute))
		require.NoError(t, err)
		require.Nil(t, missing)
	}
	commentReceipt, err := receiver.LookupCommentIdempotency(ctx, issue.UID, "comment-key", since)
	require.NoError(t, err)
	require.NotNil(t, commentReceipt)
	require.Equal(t, issue.UID, commentReceipt.IssueUID)
	require.Equal(t, local.ID, commentReceipt.Comment.IssueID)
	require.Equal(t, comment.UID, commentReceipt.Comment.UID)
	require.Equal(t, comment.Body, commentReceipt.Comment.Body)
	require.Equal(t, "comment-fingerprint", commentReceipt.Fingerprint)
	require.Equal(t, commented.UID, commentReceipt.Event.UID)
	require.Equal(t, commented.ContentHash, commentReceipt.Event.ContentHash)
	require.Equal(t, commented.Payload, commentReceipt.Event.Payload)
	missingComment, err := receiver.LookupCommentIdempotency(ctx, blocker.UID, "comment-key", since)
	require.NoError(t, err)
	require.Nil(t, missingComment)
	missingComment, err = receiver.LookupCommentIdempotency(ctx, issue.UID, "comment-key", time.Now().Add(time.Minute))
	require.NoError(t, err)
	require.Nil(t, missingComment)
	after, err := receiver.MaxEventID(ctx)
	require.NoError(t, err)
	require.Equal(t, before, after, "lookups must not append mutation events")
	return nil
}
