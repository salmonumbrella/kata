package relaytest

import (
	"encoding/json/v2"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
)

// A removed template still belongs to the immutable delivery and reset history.
func runRetainedRecurringChecklist(t *testing.T, root db.Storage, backend dbtest.Backend) {
	ctx := t.Context()
	project, _, job, _ := dbtest.RecurringFixture(t, root, "all")
	_, err := root.EnableProjectFederation(ctx, project.ID, "operator")
	require.NoError(t, err)
	pin, private := rootRecoveryKey(t, root, project.UID)
	require.NoError(t, root.PinRootAuthority(ctx, pin))
	signer := db.RootAttributionSigner{AuthorityUID: root.InstanceUID(), PrivateKey: private}
	downstream := backend.Open(t)
	t.Cleanup(func() { require.NoError(t, downstream.Close()) })
	binding, epoch := setupRelayHop(t, root, downstream, project, "checklist-peer", false)
	const feature = db.CronRecurringChecklistEventFeature
	older := db.WithRelayPeerEventFeatures(ctx, strings.Replace(db.SupportedEventFeatures, feature, "", 1))
	capable := db.WithRelayPeerEventFeatures(ctx, db.SupportedEventFeatures)

	// Establish a real acknowledged prefix while the job has no template.
	syncRelayHop(older, t, root, nil, binding, epoch, db.RelayStreamEvent)
	ack, err := root.RelayAcknowledgedThrough(ctx, binding, epoch, db.RelayStreamEvent)
	require.NoError(t, err)
	require.Positive(t, ack)
	steps := []string{"Count", "Reconcile"}
	templated, retained := dbtest.ReplaceRecurringChecklist(t, root, job, steps)
	cleared, removal := dbtest.ReplaceRecurringChecklist(t, root, templated, nil)
	current, err := root.CronJob(ctx, project.ID, job.UID)
	require.NoError(t, err)
	require.Equal(t, cleared.DefinitionEventUID, current.DefinitionEventUID)
	require.Nil(t, current.Definition.Issue.Checklist)
	q := root.(dbtest.RecurringProbeQuerier)
	required, err := db.ProjectRequiredEventFeatures(ctx, q, project.UID, backend.Name == "postgres")
	require.NoError(t, err)
	require.NotContains(t, required, feature)
	require.NoError(t, db.RequireProjectEventFeatures(older, q, project.UID, backend.Name == "postgres"))

	type relayState struct {
		rows        []db.ImportRecord
		enrollments []db.FederationEnrollment
		history     []db.Event
		watermark   int64
		checkpoint  string
		superseded  string
	}
	state := func() relayState {
		t.Helper()
		var result relayState
		result.rows = dbtest.RelayStateForBinding(t, root, binding)
		enrollments, err := root.ListFederationEnrollments(ctx)
		require.NoError(t, err)
		require.Len(t, enrollments, 1)
		require.Equal(t, binding, enrollments[0].RelayBindingUID)
		result.enrollments = enrollments
		result.history, err = root.EventsAfter(ctx, db.EventsAfterParams{ProjectID: project.ID, Limit: 100})
		require.NoError(t, err)
		require.Less(t, len(result.history), 100)
		result.watermark, err = root.MaxEventID(ctx)
		require.NoError(t, err)
		for entry, err := range root.ExportMeta(ctx) {
			require.NoError(t, err)
			switch entry.Key {
			case db.RelayResetMetadataPrefix + project.UID + "." + binding:
				result.checkpoint = entry.Value
			case db.RelayResetSupersededMetadataKey(project.UID, binding):
				result.superseded = entry.Value
			}
		}
		return result
	}
	checkSource := func(event db.RemoteEvent) {
		t.Helper()
		require.Equal(t, retained.UID, event.EventUID)
		require.Equal(t, retained.ContentHash, event.ContentHash)
		require.Equal(t, retained.Payload, string(event.Payload))
		var body db.CronDefinitionEvent
		require.NoError(t, json.Unmarshal(event.Payload, &body))
		require.Equal(t, job.UID, body.UID)
		definition, err := cron.DecodeJob(body.Definition)
		require.NoError(t, err)
		require.Equal(t, steps, definition.Issue.Checklist)
	}

	pending := unacknowledgedRelayOutbox(t, root, binding, epoch)[db.RelayStreamEvent]
	require.Len(t, pending, 2)
	require.Equal(t, retained.UID, pending[0].SourceUID)
	require.Equal(t, removal.UID, pending[1].SourceUID)
	require.False(t, pending[0].Emitted)
	require.False(t, pending[1].Emitted)
	before := state()
	require.Empty(t, before.checkpoint)
	require.Empty(t, before.superseded)
	require.Equal(t, epoch, before.enrollments[0].RelayResetEpoch)
	refused, err := root.PendingRelayDeliveries(older, binding, db.RelayStreamEvent, 100)
	require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
	require.ErrorContains(t, err, feature)
	require.Empty(t, refused)
	require.Equal(t, before, state(), "refusal changed the outbox, cursors, epoch or history")
	offered, err := root.PendingRelayDeliveries(capable, binding, db.RelayStreamEvent, 100)
	require.NoError(t, err)
	require.Len(t, offered, 2)
	for i, envelope := range offered {
		require.Equal(t, pending[i].ID, envelope.Sequence)
		require.Equal(t, pending[i].SourceUID, envelope.SourceUID)
		require.Equal(t, pending[i].SourceHash, envelope.SourceHash)
	}
	source, err := db.DecodeRelaySourceEvent(offered[0].Body)
	require.NoError(t, err)
	checkSource(source)
	again, err := root.PendingRelayDeliveries(capable, binding, db.RelayStreamEvent, 100)
	require.NoError(t, err)
	require.Equal(t, offered, again)

	resetter := root.(db.RelayResetStore)
	refuseReset := func(want relayState) {
		t.Helper()
		refused, err := resetter.CreateRelayReset(older, binding, signer)
		require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
		require.ErrorContains(t, err, feature)
		require.Zero(t, refused)
		require.Equal(t, want, state(), "refusal changed the checkpoint, epoch, cursors or history")
	}
	fresh := state()
	require.Empty(t, fresh.checkpoint)
	refuseReset(fresh)
	checkpoint, err := resetter.CreateRelayReset(capable, binding, signer)
	require.NoError(t, err)
	require.Equal(t, epoch+1, checkpoint.Translation.Authority.Epoch)
	require.NoError(t, db.VerifyRootResetManifest(pin, checkpoint.Manifest, checkpoint.Snapshot))
	cached := state()
	require.NotEmpty(t, cached.checkpoint)
	require.NotEmpty(t, cached.superseded)
	refuseReset(cached)
	retry, err := resetter.CreateRelayReset(capable, binding, signer)
	require.NoError(t, err)
	require.Equal(t, checkpoint, retry)
	require.Equal(t, cached, state())

	var history [][]byte
	require.NoError(t, json.Unmarshal(retry.Snapshot.Events, &history))
	found := 0
	for _, body := range history {
		event, err := db.DecodeRelaySourceEvent(body)
		require.NoError(t, err)
		if event.EventUID == retained.UID {
			checkSource(event)
			found++
		}
	}
	require.Equal(t, 1, found)
	installer := downstream.(db.RelayResetStore)
	require.NoError(t, installer.InstallRelayReset(ctx, binding, retry.Manifest, retry.Snapshot, retry.Translation))
	replica, err := downstream.ProjectByUID(ctx, project.UID)
	require.NoError(t, err)
	installed, err := downstream.CronJob(ctx, replica.ID, job.UID)
	require.NoError(t, err)
	require.Equal(t, cleared.DefinitionEventUID, installed.DefinitionEventUID)
	require.Equal(t, cleared.DefinitionHLC, installed.DefinitionHLC)
	require.Equal(t, cleared.Definition, installed.Definition)
	require.Nil(t, installed.Definition.Issue.Checklist)
	stored, err := downstream.EventsByUIDs(ctx, replica.ID, []string{retained.UID})
	require.NoError(t, err)
	require.Len(t, stored, 1)
	checkSource(dbtest.PortableNativeEvent(stored[0]))
}
