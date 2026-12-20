package daemon

import (
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestEventDisplayContribution(t *testing.T) {
	event := db.Event{Type: "issue.updated", Payload: `{"attributed_teammate":"writer"}`, Actor: "actor", ContentHash: "unchanged"}
	envelope := eventToEnvelope(event)
	data, err := json.Marshal(envelope)
	require.NoError(t, err)
	var fields map[string]any
	require.NoError(t, json.Unmarshal(data, &fields))
	require.Equal(t, "writer", fields["attributed_teammate"])
	require.Equal(t, event.Payload, string(envelope.Payload))
	require.Equal(t, event.ContentHash, envelope.ContentHash)
}

func TestPortableEventEnvelopeOmitsLocalAttribution(t *testing.T) {
	event := db.Event{ID: 7, Type: "issue.updated", Payload: `{"value":"kept"}`, Model: "synthetic-model", Harness: "synthetic-harness", MatchedBy: "synthetic-match"}
	local := eventToEnvelope(event)
	require.Equal(t, event.Model, local.Model)
	require.Equal(t, event.Harness, local.Harness)
	require.Equal(t, event.MatchedBy, local.MatchedBy)
	portable := toPortableEnvelopes([]db.Event{event})
	data, err := json.Marshal(portable)
	require.NoError(t, err)
	var fields []map[string]any
	require.NoError(t, json.Unmarshal(data, &fields))
	require.Len(t, fields, 1)
	for _, key := range []string{"model", "harness", "matched_by"} {
		require.NotContains(t, fields[0], key)
	}
	require.Equal(t, event.ID, portable[0].EventID)
	require.Equal(t, event.Payload, string(portable[0].Payload))
}
