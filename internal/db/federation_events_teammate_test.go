package db

import (
	"encoding/json/jsontext"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateFederationEntries(t *testing.T) {
	for _, test := range []struct {
		name      string
		eventType string
		payload   string
		wantField string
	}{
		{name: "comment absent", eventType: "issue.commented", payload: `{}`},
		{name: "comment null", eventType: "issue.commented", payload: `{"teammate":null}`},
		{name: "comment empty", eventType: "issue.commented", payload: `{"teammate":""}`},
		{name: "snapshot absent", eventType: "issue.snapshot", payload: `{"comments":[{}]}`},
		{name: "snapshot null", eventType: "issue.snapshot", payload: `{"comments":[{"teammate":null}]}`},
		{name: "snapshot empty", eventType: "issue.snapshot", payload: `{"comments":[{"teammate":""}]}`},
		{name: "created valid", eventType: "issue.created", payload: `{"comments":[{"teammate":"reviewer-7"}]}`},
		{name: "created absent", eventType: "issue.created", payload: `{"comments":[{}]}`},
		{name: "created null", eventType: "issue.created", payload: `{"comments":[{"teammate":null}]}`},
		{name: "created empty", eventType: "issue.created", payload: `{"comments":[{"teammate":""}]}`},
		{name: "metadata remains generic", eventType: "issue.snapshot", payload: `{"metadata":{"teammate":"@opaque"}}`},
		{name: "comment invalid handle", eventType: "issue.commented", payload: `{"teammate":"@invalid"}`, wantField: "teammate"},
		{name: "comment non-string", eventType: "issue.commented", payload: `{"teammate":42}`, wantField: "teammate"},
		{name: "snapshot invalid handle", eventType: "issue.snapshot", payload: `{"comments":[{"teammate":"@invalid"}]}`, wantField: "teammate"},
		{name: "snapshot non-string", eventType: "issue.snapshot", payload: `{"comments":[{"teammate":42}]}`, wantField: "teammate"},
		{name: "created invalid handle", eventType: "issue.created", payload: `{"comments":[{"teammate":"@invalid"}]}`, wantField: "teammate"},
		{name: "created non-string", eventType: "issue.created", payload: `{"comments":[{"teammate":42}]}`, wantField: "teammate"},
		{name: "invalid reservation", eventType: "issue.assignment_renewed", payload: `{"claim_with_children":"true"}`, wantField: "claim_with_children"},
		{name: "null reservation", eventType: "issue.snapshot", payload: `{"claim_with_children":null}`, wantField: "claim_with_children"},
		{name: "invalid snapshot digest", eventType: "issue.snapshot", payload: `{"claim_session":"invalid"}`, wantField: "claim_session"},
		{name: "invalid restated digest", eventType: "issue.restated", payload: `{"claim_session":"invalid"}`, wantField: "claim_session"},
		{name: "uppercase digest", eventType: "issue.assigned", payload: `{"claim_session":"` + strings.Repeat("A", 64) + `"}`, wantField: "claim_session"},
		{name: "non-string digest", eventType: "issue.assigned", payload: `{"claim_session":42}`, wantField: "claim_session"},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := ValidateFederationEntries(test.eventType, "event-1", jsontext.Value(test.payload))
			if test.wantField != "" {
				assert.ErrorIs(t, err, ErrFederationIngestValidation)
				assert.ErrorContains(t, err, test.wantField)
				assert.ErrorContains(t, err, test.eventType)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestValidateFederationPlanningZones(t *testing.T) {
	for _, test := range []struct {
		kind, payload string
		invalid       bool
	}{
		{"issue.created", `{"metadata":{"scheduled_on":"2026-01-15T09:00[Europe/Paris]"}}`, false},
		{"issue.created", `{"metadata":{"scheduled_on":"2026-01-15T09:00[Example/SenderOnly]"}}`, true},
		{"issue.metadata_updated", `{"diff":{"deadline_on":{"to":"2026-01-15[Example/SenderOnly]"}}}`, true},
		{"issue.moved", `{"snapshot":{"metadata":{"scheduled_on":"2026-01-15[Example/SenderOnly]"}}}`, true},
		{"issue.snapshot", `{"metadata":{"scheduled_on":"2026-01-15T09:00"}}`, false},
	} {
		err := ValidateFederationEntries(test.kind, "event-1", jsontext.Value(test.payload))
		if test.invalid {
			require.ErrorIs(t, err, ErrFederationIngestValidation, test.kind)
		} else {
			require.NoError(t, err, test.kind)
		}
	}
}
