package db

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestLifecycleFoldRevalidatesPortableHistory(t *testing.T) {
	events := []FoldEvent{
		testEvent("issue.created", 1, `{"title":"initial","author":"agent","status":"open"}`),
		testEvent("issue.updated", 2, `{"title":"old"}`),
	}
	ctx, err := PrepareLifecycleFold(t.Context(), events)
	require.NoError(t, err)
	require.NotNil(t, matchingLifecycleFold(ctx, events))
	// A failed writer may restrict the projection before retrying.
	first := LifecycleFold(ctx, events)
	RestrictFoldProject(&first, "other")
	require.Equal(t, FoldEvents(events), LifecycleFold(ctx, events))

	changed := events[1]
	changed.Payload = []byte(`{"title":"new"}`)
	rewritten := events[0]
	rewritten.Actor = "new-actor"
	for _, history := range [][]FoldEvent{
		events[:1], {events[0], changed}, {rewritten, events[1]},
		{events[1], events[0]}, {events[0], events[1], testEvent("issue.updated", 3, `{"title":"late"}`)},
	} {
		require.Nil(t, matchingLifecycleFold(ctx, history))
		require.Equal(t, FoldEvents(history), LifecycleFold(ctx, history))
	}
	require.NotNil(t, matchingLifecycleFold(ctx, events))
	// A restart discards the speculative fold.
	require.Nil(t, matchingLifecycleFold(t.Context(), events))
	require.Equal(t, FoldEvents(events), LifecycleFold(t.Context(), events))
}

func TestLifecycleFoldCanceledPreparation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := PrepareLifecycleFold(ctx, nil)
	require.ErrorIs(t, err, context.Canceled)
}

func TestLifecycleRelayResetRechecksPinAndCommitment(t *testing.T) {
	public, private, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	pin := RootKeyPin{ProjectUID: "00000000000000000000000002", AuthorityUID: "00000000000000000000000003", KeyID: RootPublicKeyID(public), PublicKey: public}
	provenance, err := json.Marshal(RootResetProvenance{Keys: []RootKeyPin{pin}, Receipts: []AttributionReceipt{}, Entities: []EntityProvenance{}})
	require.NoError(t, err)
	snapshot := RootResetSnapshot{Events: []byte("[]"), Entities: []byte("[]"), Artifacts: []byte("[]"), Provenance: provenance}
	manifest, err := SignRootResetManifest(RootResetManifest{
		Version: 1, ProjectUID: pin.ProjectUID, AuthorityUID: pin.AuthorityUID, KeyID: pin.KeyID,
		ResetEpoch: 3, SnapshotUID: "00000000000000000000000007", RootBaselines: RelayStreamCursors{Events: 101, Receipts: 33, Artifacts: 7},
	}, snapshot, private)
	require.NoError(t, err)
	ctx := PrepareRelayReset(t.Context(), func(context.Context, string, string) (RootKeyPin, error) {
		return pin, nil
	}, manifest, snapshot)
	require.NotNil(t, ctx.Value(preparedRelayResetKey{}))
	_, _, err = verifiedResetPayload(ctx, pin, manifest.SnapshotDigest, snapshot)
	require.NoError(t, err)
	t.Run("receipt arrives before retry", func(t *testing.T) {
		checkLifecycleReceiptRetry(ctx, t, pin, private, manifest, snapshot)
	})
	changed := pin
	changed.AuthorityUID = "00000000000000000000000009"
	_, _, err = verifiedResetPayload(ctx, changed, manifest.SnapshotDigest, snapshot)
	require.Error(t, err)
	snapshot.Entities = nil
	_, _, err = verifiedResetPayload(ctx, pin, "different", snapshot)
	require.Error(t, err)
}

func TestSnapshotDeletionPredictionKeepsOtherOrigins(t *testing.T) {
	local := testEvent("issue.snapshot", 1, `{"title":"old"}`)
	remote := testEvent("issue.snapshot", 2, `{"title":"winning"}`)
	remote.OriginInstanceUID = "other"
	issue := local.IssueUID
	ctx, err := PrepareSnapshotDeletion(t.Context(), nil, 1, local.OriginInstanceUID, []Event{
		{UID: local.UID, OriginInstanceUID: local.OriginInstanceUID, Type: local.Type, IssueUID: &issue},
		{UID: remote.UID, OriginInstanceUID: remote.OriginInstanceUID, Type: remote.Type, IssueUID: &issue},
	}, func(_ context.Context, _ *sql.Tx, _ int64, scope []string) ([]FoldEvent, error) {
		require.Equal(t, []string{issue}, scope)
		return []FoldEvent{local, remote}, nil
	})
	require.NoError(t, err)
	prepared := matchingLifecycleFold(ctx, []FoldEvent{remote})
	require.NotNil(t, prepared)
	require.Nil(t, matchingLifecycleFold(ctx, []FoldEvent{local, remote}))
	require.Equal(t, []FoldEvent{remote}, prepared.events)
	require.Equal(t, FoldEvents([]FoldEvent{remote}), prepared.projection)
}

func TestLifecycleRelayFoldRetainsCatalogPrefix(t *testing.T) {
	created := testEvent("issue.created", 2, `{"title":"initial","author":"agent","status":"open"}`)
	snapshot := []FoldEvent{created}
	ordinary, err := PrepareLifecycleFold(t.Context(), snapshot)
	require.NoError(t, err)
	relay := context.WithValue(ordinary, preparedRelayResetKey{}, &preparedRelayReset{pin: RootKeyPin{ProjectUID: created.ProjectUID}})
	rename := testEvent("project.renamed", 1, `{"name":"new-name"}`)
	rename.IssueUID = ""
	history := []FoldEvent{rename, created}
	require.NotNil(t, matchingLifecycleFold(relay, history))
	require.Nil(t, matchingLifecycleFold(ordinary, history))
	require.Equal(t, FoldEvents(history), LifecycleFold(relay, history))

	late := testEvent("issue.updated", 3, `{"title":"new"}`)
	changed := append(history, late)
	require.Nil(t, matchingLifecycleFold(relay, changed))
	require.Equal(t, FoldEvents(changed), LifecycleFold(relay, changed))
	history[0].Type = "project.author_rewritten"
	require.Nil(t, matchingLifecycleFold(relay, history))
}

type lifecycleReceiptBackend struct {
	RelayResetBackend
	pin   RootKeyPin
	event Event
	rows  []RelayRetainedReceiptRow
}

func (b *lifecycleReceiptBackend) RelayPostCheckpointReceipts(context.Context, int64, string, int64, int64) ([]RelayRetainedReceiptRow, error) {
	return b.rows, nil
}

func (*lifecycleReceiptBackend) MetaValuesWithPrefix(context.Context, string) ([]string, error) {
	return nil, nil
}

func (b *lifecycleReceiptBackend) RootPin(context.Context, string, string) (RootKeyPin, error) {
	return b.pin, nil
}

func (b *lifecycleReceiptBackend) StoredEvent(context.Context, int64) (Event, error) {
	return b.event, nil
}

func checkLifecycleReceiptRetry(ctx context.Context, t *testing.T, pin RootKeyPin, private ed25519.PrivateKey, manifest RootResetManifest, snapshot RootResetSnapshot) {
	t.Helper()
	backend := &lifecycleReceiptBackend{pin: pin}
	protocol := RelayResetProtocol{Backend: backend}
	attempt := func() ([]FoldEvent, RootResetProvenance) {
		t.Helper()
		events, provenance, err := verifiedResetPayload(ctx, pin, manifest.SnapshotDigest, snapshot)
		require.NoError(t, err)
		require.Empty(t, events)
		require.Empty(t, provenance.Receipts)
		events, err = protocol.RetainPostCheckpointEvents(ctx, 1, pin.ProjectUID, pin, events, &provenance)
		require.NoError(t, err)
		return remoteResetFoldEvents(events), provenance
	}
	first, _ := attempt()
	require.NotNil(t, matchingLifecycleFold(ctx, first))

	issue := "00000000000000000000000008"
	event := Event{
		ID: 1, UID: "00000000000000000000000009", ProjectUID: pin.ProjectUID, ProjectName: "hub-project",
		OriginInstanceUID: pin.AuthorityUID, IssueUID: &issue, Type: "issue.created", Actor: "agent",
		Payload: `{"title":"late","author":"agent","status":"open"}`, HLCPhysicalMS: 1000, CreatedAt: time.Unix(1, 0).UTC(),
	}
	hash, err := RemoteEventContentHash(RemoteEventFromStored(event))
	require.NoError(t, err)
	event.ContentHash = hash
	backend.event = event
	receipt, err := SignRootReceipt(AttributionReceipt{
		Version: 1, ProjectUID: pin.ProjectUID, EventUID: event.UID, ContentHash: hash,
		AuthorityUID: pin.AuthorityUID, AccountableActor: "member", SourceActor: event.Actor,
		IngressInstanceUID: event.OriginInstanceUID, AcceptedAt: event.CreatedAt,
		ResetEpoch: manifest.ResetEpoch, Sequence: 34, KeyID: pin.KeyID,
	}, private)
	require.NoError(t, err)
	raw, err := json.Marshal(receipt)
	require.NoError(t, err)
	backend.rows = []RelayRetainedReceiptRow{{
		EventID: event.ID, Receipt: string(raw), ContentHash: hash,
		ResetEpoch: receipt.ResetEpoch, Sequence: receipt.Sequence, KeyID: pin.KeyID,
	}}
	for range 2 {
		history, provenance := attempt()
		require.Len(t, provenance.Receipts, 1)
		require.Len(t, provenance.Entities, 1)
		require.Nil(t, matchingLifecycleFold(ctx, history))
		require.Equal(t, "late", LifecycleFold(ctx, history).Issues[issue].Title)
	}
}
