package db_test

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
)

func TestChecklistSkipPayloadFeatures(t *testing.T) {
	const list = `[{"id":"a","done":false,"sk\u0069pped":true}]`
	const doc = `{"metadata":{"checkl\u0069st":` + list + `}}`
	const feature = db.ChecklistSkipEventFeature
	for _, tc := range []struct{ kind, payload, want string }{
		{"issue.created", doc, feature},
		{"issue.snapshot", doc, feature},
		{"projection.issue", doc, feature},
		{db.RepeatedImportEventType, doc, db.MergeEventFeatures(feature, db.RepeatedAdoptionEventFeature)},
		{"issue.moved", `{"snapshot":` + doc + `}`, db.MergeEventFeatures(feature, db.IssueMoveEventFeature)},
		{"issue.metadata_updated", `{"diff":{"checklist":{"from":null,"to":` + list + `}}}`, feature},
		{"issue.metadata_updated", `{"diff":{"checklist":{"from":` + list + `,"to":null}}}`, feature},
		{"issue.created", `{"metadata":{"checklist":[{"done":false,"skipped":false}]}}`, ""},
		{"issue.created", `{"metadata":{"checklist":[{"done":false,"skipped":"false"}]}}`, ""},
		{"issue.metadata_updated", `{"diff":{"checklist":{"from":[{"skipped":null}],"to":null}}}`, ""},
		{"issue.created", `{"metadata":{"checklist":[{"skipped":false},{"skipped":true}]}}`, feature},
		{"issue.created", `{"metadata":{"custom":{"checklist":` + list + `}}}`, ""},
		{"issue.created", `{"metadata":{"checklist":[{"extra":{"skipped":true}}]}}`, ""},
		{"project.metadata_updated", `{"diff":{"checklist":{"to":` + list + `}}}`, ""},
		{"issue.closed", `{"evidence":[{"skipped":true}]}`, ""},
		{"cron.run.observed", `{"status":"skipped"}`, db.MergeEventFeatures(db.CronEventFeature, db.CronRunSkippedEventFeature)},
	} {
		got, err := db.PayloadRequiredFeatures(tc.kind, tc.payload)
		require.NoError(t, err, tc.kind)
		require.Equal(t, tc.want, got, "%s %s", tc.kind, tc.payload)
	}
	version, required, err := db.FederationEventPayloadWireVersion("issue.created", jsontext.Value(doc))
	require.NoError(t, err)
	require.Equal(t, 30, version)
	require.Equal(t, feature, required)
	require.NoError(t, db.RequireEventFeatures(db.SupportedEventFeatures, feature))
}

func TestChecklistSkipRetainedRelayFeatures(t *testing.T) {
	const payload = `{"metadata":{"checklist":[{"id":"a","done":false,"skipped":true}]}}`
	event := db.RemoteEvent{Type: "issue.snapshot", Payload: jsontext.Value(payload)}
	var err error
	event.ContentHash, err = db.RemoteEventContentHash(event)
	require.NoError(t, err)
	body, err := db.EncodeRelaySourceEvent(event)
	require.NoError(t, err)
	envelope := db.RelayEnvelope{Stream: db.RelayStreamEvent, Body: body}
	old := strings.ReplaceAll(db.SupportedEventFeatures, ","+db.ChecklistSkipEventFeature, "")
	legacy := db.WithRelayPeerEventFeatures(t.Context(), old)
	aware := db.WithRelayPeerEventFeatures(t.Context(), db.SupportedEventFeatures)
	require.ErrorIs(t, feddb.RequireRelayEnvelopeFeatures(legacy, envelope), db.ErrUnsupportedEventFeatures)
	require.NoError(t, feddb.RequireRelayEnvelopeFeatures(aware, envelope))
	require.NoError(t, feddb.RequireRelayEnvelopeFeatures(t.Context(), envelope))
	required, err := db.RelayBatchRequiredFeatures(db.RelayBatch{Stream: db.RelayStreamEvent, Envelopes: []db.RelayEnvelope{envelope}})
	require.NoError(t, err)
	require.Equal(t, db.ChecklistSkipEventFeature, required)
	records, err := json.Marshal([][]byte{body})
	require.NoError(t, err)
	for _, snapshot := range []db.RootResetSnapshot{
		{Events: records, Entities: []byte(`[]`)},
		{Events: []byte(`[]`), Entities: records},
	} {
		required, err := db.RelayResetRequiredFeatures(snapshot)
		require.NoError(t, err)
		require.Equal(t, db.ChecklistSkipEventFeature, required)
		require.ErrorIs(t, db.RequireRelayCheckpointFeatures(legacy, snapshot), db.ErrUnsupportedEventFeatures)
		require.NoError(t, db.RequireRelayCheckpointFeatures(aware, snapshot))
	}
}
