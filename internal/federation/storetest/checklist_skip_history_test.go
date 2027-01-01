package storetest

import (
	"encoding/json/jsontext"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/federation/federationtest"
	"go.kenn.io/kata/internal/metadata"
)

func TestChecklistSkipPendingLegacyHistory(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		for _, transport := range []string{"direct", "relay"} {
			for _, state := range []string{"unseen", "retained"} {
				t.Run(backend+"/"+transport+"/"+state, func(t *testing.T) {
					checkChecklistSkipPendingHistory(t, backend, transport, state == "retained")
				})
			}
		}
	}
}

func checkChecklistSkipPendingHistory(t *testing.T, backend, transport string, retained bool) {
	t.Helper()
	ctx := t.Context()
	root := federationtest.NewRecoveryRoot(t, backend)
	spoke := federationtest.NewRelayMatrixNode(t, backend, "spoke-member")
	if transport == "direct" {
		enrollLegacyRelaySpoke(t, root, spoke)
	} else {
		federationtest.EnrollRelayMatrixReplica(t, root, spoke, "relay-project", true)
	}
	federationtest.SyncRelayMatrixNode(t, spoke)
	actor := spoke.Credential.Actor
	issue, created, err := spoke.Store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: spoke.Project.ID, Title: "Review", Author: actor,
	})
	require.NoError(t, err)
	federationtest.SyncRelayMatrixNode(t, spoke)
	binding, err := spoke.Store.FederationBindingByProject(ctx, spoke.Project.ID)
	require.NoError(t, err)

	const legacy = `[{"id":"01ARZ3NDEKTSV4RRFFQ69G5FAV","text":"Review","done":false,"skipped":"false"}]`
	const repaired = `[{"id":"01ARZ3NDEKTSV4RRFFQ69G5FAV","text":"Review","done":false}]`
	// Seed the immutable event an older writer could produce. Keep the real
	// event hash, local origin, metadata merge marker and delivery queues.
	payload, err := db.MarshalIssueMetadataUpdatePayload(map[string]metadata.KeyDiff{
		"checklist": {To: jsontext.Value(legacy)},
	}, issue.Revision+1, created.CreatedAt.UTC().Format(db.EventTimestampFormat))
	require.NoError(t, err)
	old := dbtest.NewRemoteEvent(t, spoke.Project, &issue.UID, "issue.metadata_updated", actor,
		spoke.Store.InstanceUID(), created.HLCPhysicalMS+1, payload)
	inserted, err := spoke.Store.InsertRemoteEvent(ctx, spoke.Project.ID, old)
	require.NoError(t, err)
	require.True(t, inserted)
	require.NoError(t, spoke.Store.MaterializeFederatedProject(ctx, spoke.Project.ID))
	before, err := spoke.Store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.JSONEq(t, `{"checklist":`+legacy+`}`, string(before.Metadata))
	repair, err := spoke.Store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
		IssueID: before.ID, Actor: actor, IfMatchRev: &before.Revision,
		Patch: map[string]jsontext.Value{"checklist": jsontext.Value(repaired)},
	})
	require.NoError(t, err)
	require.True(t, repair.Changed)
	require.JSONEq(t, `{"checklist":`+repaired+`}`, string(repair.Issue.Metadata))
	pending, _, err := spoke.Store.PendingFederationPushStats(ctx, spoke.Project.ID, spoke.Store.InstanceUID(), binding.PushCursorEventID)
	require.NoError(t, err)
	require.Equal(t, int64(2), pending)

	if retained {
		// Model a receiver that already committed the original before upgrade
		// but whose acknowledgement never reached the sender.
		inserted, err = root.Store.InsertRemoteEvent(ctx, root.Project.ID, old)
		require.NoError(t, err)
		require.True(t, inserted)
		require.NoError(t, root.Store.MaterializeFederatedProject(ctx, root.Project.ID))
	}
	var acknowledged int64
	if c := binding.RelayConfig; c != nil {
		acknowledged, err = spoke.Store.RelayAcknowledgedThrough(ctx, c.BindingUID, c.ResetEpoch, db.RelayStreamEvent)
		require.NoError(t, err)
	}
	err = federation.SyncFederationOnce(ctx, spoke.Store, binding, spoke.Credential)
	if retained {
		require.NoError(t, err)
		got, err := root.Store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		require.JSONEq(t, `{"checklist":`+repaired+`}`, string(got.Metadata))
		events, err := root.Store.EventsByUIDs(ctx, root.Project.ID, []string{old.EventUID, repair.Event.UID})
		require.NoError(t, err)
		require.Len(t, events, 2)
		require.Equal(t, old.ContentHash, events[0].ContentHash)
		require.Equal(t, repair.Event.ContentHash, events[1].ContentHash)
		return
	}

	// The repair cannot authenticate an unseen predecessor. This is why the
	// old-daemon drain is a cutover prerequisite.
	var refusal *federation.HubStatusError
	require.ErrorAs(t, err, &refusal)
	require.Equal(t, http.StatusBadRequest, refusal.StatusCode)
	quarantine, err := spoke.Store.ActiveFederationQuarantine(ctx, spoke.Project.ID, db.FederationQuarantineDirectionPush)
	require.NoError(t, err)
	require.Equal(t, []string{old.EventUID, repair.Event.UID}, quarantine.EventUIDs)
	for _, eventUID := range quarantine.EventUIDs {
		_, err = root.Store.EventsByUIDs(ctx, root.Project.ID, []string{eventUID})
		require.ErrorIs(t, err, db.ErrNotFound)
	}
	if c := binding.RelayConfig; c != nil {
		after, err := spoke.Store.RelayAcknowledgedThrough(ctx, c.BindingUID, c.ResetEpoch, db.RelayStreamEvent)
		require.NoError(t, err)
		require.Equal(t, acknowledged, after)
	} else {
		after, err := spoke.Store.FederationBindingByProject(ctx, spoke.Project.ID)
		require.NoError(t, err)
		require.Equal(t, binding.PushCursorEventID, after.PushCursorEventID)
	}
}
