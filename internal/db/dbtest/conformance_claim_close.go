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

func checkProviderCloseReleasesClaim(t *testing.T, store db.Storage) error {
	for _, mode := range []string{"one-way", "two-way"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			issue, observe := providerIssue(t, store, mode)
			_, err := store.EnableProjectFederation(ctx, issue.ProjectID, "worker")
			require.NoError(t, err)
			leaseTask(t, store, issue, db.ClaimPrincipal{HolderInstanceUID: MustUID(t), Holder: "alice"})
			syncStatus := func(status, reason string) []db.Event {
				t.Helper()
				events := observe(status, reason)
				current, err := store.IssueByID(ctx, issue.ID)
				require.NoError(t, err)
				require.Equal(t, status, current.Status)
				return events
			}
			events := syncStatus("closed", "wontfix")
			events = append(events, syncStatus("open", "")...)
			assert.NoError(t, store.CheckClaimGate(ctx, db.ClaimGateParams{ProjectID: issue.ProjectID, IssueRef: issue.UID, Principal: db.ClaimPrincipal{HolderInstanceUID: store.InstanceUID(), Holder: "bob"}}))
			var claims []string
			for _, event := range events {
				if event.Type == "claim.released" || event.Type == "claim.violated" {
					claims = append(claims, event.Type)
				}
			}
			assert.Equal(t, []string{"claim.released"}, claims)
		})
	}
	return nil
}

func checkClosingClaimViolation(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	p, err := store.CreateProject(ctx, "claim-hub")
	require.NoError(t, err)
	_, err = store.EnableProjectFederation(ctx, p.ID, "worker")
	require.NoError(t, err)
	holder := db.ClaimPrincipal{HolderInstanceUID: store.InstanceUID(), Holder: "alice"}
	task := func() db.Issue {
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "Task", Author: "alice"})
		require.NoError(t, err)
		leaseTask(t, store, issue, holder)
		return issue
	}
	first, second := task(), task()
	peer := MustUID(t)
	clock := time.Now().UnixMilli() + 1000
	push := func(issue db.Issue, kind, payload string) string {
		t.Helper()
		clock++
		e := NewRemoteEvent(t, p, &issue.UID, kind, "bob", peer, clock, jsontext.Value(payload))
		_, err := store.IngestFederationEvents(ctx, db.FederationIngestParams{ProjectID: p.ID, SpokeInstanceUID: peer, Events: []db.FederationIngestEvent{{Event: e, SourceEventID: clock}}})
		require.NoError(t, err)
		return e.EventUID
	}
	edit := push(first, "issue.updated", `{"title":"Edited"}`)
	closeUID := push(second, "issue.closed", `{"reason":"done","closed_at":"2026-10-19T12:00:00Z"}`)
	rows, count, err := store.UnresolvedClaimViolationsForProject(ctx, p.ID, 5)
	require.NoError(t, err)
	assert.EqualValues(t, 2, count)
	require.Len(t, rows, 2)
	assert.Equal(t, closeUID, rows[0].OffendingEventUID)
	assert.Equal(t, edit, rows[1].OffendingEventUID)
	rows, count, err = store.UnresolvedClaimViolationsForIssue(ctx, p.ID, second.UID, 5)
	require.NoError(t, err)
	require.EqualValues(t, 1, count)
	require.Len(t, rows, 1)
	assert.Equal(t, closeUID, rows[0].OffendingEventUID)
	assert.Equal(t, "bob", rows[0].Actor)
	assert.Equal(t, peer, rows[0].OffendingOriginInstanceUID)
	closer := db.ClaimPrincipal{HolderInstanceUID: peer, Holder: "bob"}
	leaseTask(t, store, second, closer)
	rows, count, err = store.UnresolvedClaimViolationsForIssue(ctx, p.ID, second.UID, 5)
	require.NoError(t, err)
	require.EqualValues(t, 1, count)
	require.Len(t, rows, 1)
	assert.Equal(t, closeUID, rows[0].OffendingEventUID)
	rows, count, err = store.UnresolvedClaimViolationsForProject(ctx, p.ID, 5)
	require.NoError(t, err)
	require.EqualValues(t, 2, count)
	require.Len(t, rows, 2)
	assert.Equal(t, closeUID, rows[0].OffendingEventUID)
	released, err := store.ReleaseClaim(ctx, db.ReleaseClaimParams{ProjectID: p.ID, IssueRef: second.UID, Principal: closer})
	require.NoError(t, err)
	require.True(t, released.Granted)
	_, count, err = store.UnresolvedClaimViolationsForIssue(ctx, p.ID, second.UID, 5)
	require.NoError(t, err)
	require.Zero(t, count)
	_, _, _, err = store.CloseIssueWithEvents(ctx, first.ID, "done", "alice", "", nil)
	require.NoError(t, err)
	rows, count, err = store.UnresolvedClaimViolationsForProject(ctx, p.ID, 5)
	require.NoError(t, err)
	assert.Zero(t, count)
	assert.Empty(t, rows)
	return nil
}
