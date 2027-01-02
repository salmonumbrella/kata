package dbtest

import (
	"encoding/json/jsontext"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func leaseTask(t *testing.T, store db.Storage, issue db.Issue, holder db.ClaimPrincipal) {
	t.Helper()
	result, err := store.AcquireClaim(t.Context(), db.AcquireClaimParams{ProjectID: issue.ProjectID, IssueRef: issue.UID, Principal: holder, ClaimKind: "hard"})
	require.NoError(t, err)
	require.True(t, result.Granted)
}

func checkClosingClaimViolation(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	p, err := store.CreateProject(ctx, "claim-hub")
	require.NoError(t, err)
	_, err = store.EnableProjectFederation(ctx, p.ID, "worker")
	require.NoError(t, err)
	holder := db.ClaimPrincipal{HolderInstanceUID: store.InstanceUID(), Holder: "alice"}
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "Task", Author: "alice"})
	require.NoError(t, err)
	leaseTask(t, store, issue, holder)

	peer := MustUID(t)
	clock := time.Now().UnixMilli() + 1000
	closeEvent := NewRemoteEvent(t, p, &issue.UID, "issue.closed", "bob", peer, clock,
		jsontext.Value(`{"reason":"done","closed_at":"2026-10-19T12:00:00Z"}`))
	_, err = store.IngestFederationEvents(ctx, db.FederationIngestParams{
		ProjectID: p.ID, SpokeInstanceUID: peer,
		Events: []db.FederationIngestEvent{{Event: closeEvent, SourceEventID: clock}},
	})
	require.NoError(t, err)

	checkViolation := func() {
		t.Helper()
		rows, count, err := store.UnresolvedClaimViolationsForProject(ctx, p.ID, 5)
		require.NoError(t, err)
		assert.EqualValues(t, 1, count)
		require.Len(t, rows, 1)
		assert.Equal(t, closeEvent.EventUID, rows[0].OffendingEventUID)

		rows, count, err = store.UnresolvedClaimViolationsForIssue(ctx, p.ID, issue.UID, 5)
		require.NoError(t, err)
		assert.EqualValues(t, 1, count)
		require.Len(t, rows, 1)
		assert.Equal(t, closeEvent.EventUID, rows[0].OffendingEventUID)
		assert.Equal(t, "bob", rows[0].Actor)
		assert.Equal(t, peer, rows[0].OffendingOriginInstanceUID)
	}
	checkViolation()
	leaseTask(t, store, issue, db.ClaimPrincipal{HolderInstanceUID: peer, Holder: "bob"})
	checkViolation()
	return nil
}
