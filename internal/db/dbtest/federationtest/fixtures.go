// Package federationtest shares federation fixtures and link checks across stores.
package federationtest

import (
	"crypto/ed25519"
	"encoding/json/jsontext"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/uid"
)

// IssueCreationPayload builds a creation document for a remote issue.
func IssueCreationPayload(issueUID, actor string) jsontext.Value {
	return jsontext.Value(`{"uid":"` + issueUID + `","short_id":"` + strings.ToLower(issueUID[len(issueUID)-4:]) + `","title":"Creation","body":"","author":"` + actor + `","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`)
}

// RelayOffers enrolls a relay peer on a fresh root hub project. The returned
// function offers events to the hub in one batch, the first at the given relay
// sequence.
func RelayOffers(t *testing.T, store db.Storage, name string) (db.Project, string, func(sequence int64, events ...db.RemoteEvent) (db.RelayAcceptance, error)) {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, name)
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
	require.NoError(t, err)
	peer, offer := RelayChildOffers(t, store, project, store.InstanceUID(), "")
	return project, peer, offer
}

// RelayChildOffers enrolls a child peer and returns a function for offering its events.
func RelayChildOffers(t *testing.T, store db.Storage, project db.Project, authority, upstreamBinding string) (string, func(int64, ...db.RemoteEvent) (db.RelayAcceptance, error)) {
	t.Helper()
	ctx := t.Context()
	name := project.Name
	public, private, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	require.NoError(t, store.PinRootAuthority(ctx, db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: authority, KeyID: db.RootPublicKeyID(public), PublicKey: public}))
	//nolint:gosec // This is a deterministic fixture credential, never an operational secret.
	parent, _, err := store.CreateAPIToken(ctx, db.CreateAPITokenParams{PlaintextToken: name + "-parent-test-token", Actor: "relay-member", AdminActor: "admin"})
	require.NoError(t, err)
	writeCtx := ctx
	if authority == store.InstanceUID() {
		writeCtx = db.WithRootAttribution(ctx, db.RootAttributionSigner{AuthorityUID: authority, PrivateKey: private}, "relay-member")
	} else {
		_, err = store.SetRelayBindingConfig(ctx, project.ID, db.RelayBindingConfig{ProtocolVersion: db.RelayProtocolVersion, BindingUID: upstreamBinding, UpstreamInstanceUID: authority, AuthorityUID: authority, HubPath: []string{authority, store.InstanceUID()}, LocalActor: parent.Actor, ServeDownstream: true, ResetEpoch: 1})
		require.NoError(t, err)
	}
	peer, err := uid.New()
	require.NoError(t, err)
	//nolint:gosec // This is a deterministic fixture credential, never an operational secret.
	grant, err := store.CreateRelayEnrollment(ctx, db.CreateRelayEnrollmentParams{ProjectID: project.ID, ParentTokenID: parent.ID, SpokeInstanceUID: peer, ProtocolVersion: db.RelayProtocolVersion, Token: name + "-relay-test-token"})
	require.NoError(t, err)
	offer := func(sequence int64, events ...db.RemoteEvent) (db.RelayAcceptance, error) {
		envelopes := make([]db.RelayEnvelope, len(events))
		for i, event := range events {
			body, err := db.EncodeRelaySourceEvent(event)
			require.NoError(t, err)
			envelopes[i], err = db.SealRelayEnvelope(db.RelayEnvelope{Version: db.RelayProtocolVersion, BindingUID: grant.Enrollment.RelayBindingUID, ProjectUID: project.UID, AuthorityUID: authority, SenderInstanceUID: peer, ReceiverInstanceUID: store.InstanceUID(), Epoch: grant.Enrollment.RelayResetEpoch, Sequence: sequence + int64(i), Stream: db.RelayStreamEvent, Path: []string{peer}, SourceUID: event.EventUID, SourceHash: event.ContentHash, Body: body})
			require.NoError(t, err)
		}
		return store.AcceptRelayDeliveries(writeCtx, grant.Enrollment.RelayBindingUID, db.RelayBatch{Stream: db.RelayStreamEvent, After: sequence - 1, Envelopes: envelopes})
	}
	return peer, offer
}

// NewRemoteEvent builds a remote event with a matching content hash.
func NewRemoteEvent(
	t *testing.T,
	project db.Project,
	issueUID *string,
	eventType string,
	actor string,
	originInstanceUID string,
	physicalMS int64,
	payload jsontext.Value,
) db.RemoteEvent {
	t.Helper()
	eventUID, err := uid.New()
	require.NoError(t, err)
	event := db.RemoteEvent{
		EventUID: eventUID, OriginInstanceUID: originInstanceUID,
		ProjectUID: project.UID, ProjectName: project.Name, IssueUID: issueUID,
		Type: eventType, Actor: actor, HLCPhysicalMS: physicalMS, HLCCounter: 2,
		Payload: payload, CreatedAt: time.Date(2026, 5, 23, 12, 0, 0, 0, time.UTC),
	}
	event.ContentHash = RemoteEventHash(t, event)
	return event
}

// RemoteEventHash computes the federation content hash of a test event.
func RemoteEventHash(t *testing.T, event db.RemoteEvent) string {
	t.Helper()
	hash, err := db.EventContentHash(db.EventHashInput{
		UID: event.EventUID, OriginInstanceUID: event.OriginInstanceUID,
		ProjectUID: event.ProjectUID, ProjectName: event.ProjectName,
		IssueUID: event.IssueUID, RelatedIssueUID: event.RelatedIssueUID,
		Type: event.Type, Actor: event.Actor, HLCPhysicalMS: event.HLCPhysicalMS,
		HLCCounter: event.HLCCounter,
		CreatedAt:  event.CreatedAt.UTC().Format("2006-01-02T15:04:05.000Z"),
		Payload:    event.Payload,
	})
	require.NoError(t, err)
	return hash
}

func mustUID(t *testing.T) string {
	t.Helper()
	id, err := uid.New()
	require.NoError(t, err)
	return id
}
