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

func TestRecurringChecklistPayloadFeatures(t *testing.T) {
	const feature = "cron_recurring_checklist_v1"
	want := db.MergeEventFeatures(db.CronEventFeature, feature)
	old := strings.Replace(db.SupportedEventFeatures, feature, "", 1)
	require.NoError(t, db.RequireEventFeatures(db.SupportedEventFeatures, feature))
	for _, kind := range []string{"cron.job.created", "cron.job.updated", "cron.job.deleted", "cron.job.restored", "cron.job.snapshot"} {
		for _, payload := range []string{
			`{"definition":{"issue":{"checklist":["A","B"]}}}`,
			`{"defini\u0074ion":{"i\u0073sue":{"check\u006cist":["A"]}}}`,
			`{"definition":{"issue":{"checklist":null}}}`,
			`{"definition":{"issue":{"checklist":[]}}}`,
		} {
			got, err := db.PayloadRequiredFeatures(kind, payload)
			require.NoError(t, err)
			require.Equal(t, want, got, kind)
			version, outbound, err := db.FederationEventPayloadWireVersion(kind, jsontext.Value(payload))
			require.NoError(t, err)
			require.Equal(t, 31, version)
			require.Equal(t, want, outbound)
			require.ErrorIs(t, db.RequireEventFeatures(old, got), db.ErrUnsupportedEventFeatures)
			require.ErrorIs(t, db.RequireAdoptionEventFeatures(old, []db.CronEvent{{Type: kind, Payload: payload}}), db.ErrUnsupportedEventFeatures)
		}
	}
	for _, tc := range []struct{ kind, payload, want string }{
		{"cron.job.updated", `{"definition":{"options":{"checklist":["opaque"]}}}`, db.CronEventFeature},
		{"cron.job.updated", `{"definition":{"issue":{"body":"checklist"}}}`, db.CronEventFeature},
		{"cron.workflow.updated", `{"definition":{"options":{"checklist":["opaque"]}}}`, db.CronEventFeature},
		{"issue.created", `{"metadata":{"checklist":[]}}`, ""},
		{"project.metadata_updated", `{"definition":{"issue":{"checklist":["A"]}}}`, ""},
	} {
		got, err := db.PayloadRequiredFeatures(tc.kind, tc.payload)
		require.NoError(t, err)
		require.Equal(t, tc.want, got)
	}
}

func TestRecurringChecklistRelayCompatibility(t *testing.T) {
	const feature = db.CronRecurringChecklistEventFeature
	old := strings.Replace(db.SupportedEventFeatures, feature, "", 1)
	oldCtx := db.WithRelayPeerEventFeatures(t.Context(), old)
	currentCtx := db.WithRelayPeerEventFeatures(t.Context(), db.SupportedEventFeatures)
	for _, steps := range []string{`["Count","Count","確認"]`, `null`, `[]`, `[" "]`} {
		event := db.RemoteEvent{
			EventUID: "01ARZ3NDEKTSV4RRFFQ69G5FB1",
			Type:     "cron.job.snapshot",
			Payload:  jsontext.Value(`{"definition":{"version":1,"action":{"kind":"notify"},"issue":{"kind":"per-run","checklist":` + steps + `}}}`),
		}
		var err error
		event.ContentHash, err = db.RemoteEventContentHash(event)
		require.NoError(t, err)
		body, err := db.EncodeRelaySourceEvent(event)
		require.NoError(t, err)
		envelope := db.RelayEnvelope{Stream: db.RelayStreamEvent, Body: body}
		require.ErrorIs(t, feddb.RequireRelayEnvelopeFeatures(oldCtx, envelope), db.ErrUnsupportedEventFeatures)
		require.NoError(t, feddb.RequireRelayEnvelopeFeatures(currentCtx, envelope))
		required, err := db.RelayBatchRequiredFeatures(db.RelayBatch{Stream: db.RelayStreamEvent, Envelopes: []db.RelayEnvelope{envelope}})
		require.NoError(t, err)
		require.Equal(t, feature, required)
		records, err := json.Marshal([][]byte{body})
		require.NoError(t, err)
		for _, snapshot := range []db.RootResetSnapshot{
			{Events: records, Entities: []byte(`[]`)},
			{Events: []byte(`[]`), Entities: records},
		} {
			required, err := db.RelayResetRequiredFeatures(snapshot)
			require.NoError(t, err)
			require.Equal(t, feature, required)
			require.ErrorIs(t, db.RequireRelayCheckpointFeatures(oldCtx, snapshot), db.ErrUnsupportedEventFeatures)
			require.NoError(t, db.RequireRelayCheckpointFeatures(currentCtx, snapshot))
			if steps == `["Count","Count","確認"]` {
				require.NoError(t, feddb.RequireRepresentableCheckpoint(snapshot))
			} else {
				require.ErrorIs(t, feddb.RequireRepresentableCheckpoint(snapshot), db.ErrFederationIngestValidation)
			}
		}
	}
}
