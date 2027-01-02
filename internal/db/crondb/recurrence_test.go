package crondb

import (
	"encoding/json/jsontext"
	"testing"
	_ "time/tzdata"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestValidateRecurrenceTemplateValidatesReservedMetadata(t *testing.T) {
	err := ValidateRecurrenceTemplate("Review", jsontext.Value(`{"timezone":"Not/AZone"}`))
	require.Error(t, err)
	assert.ErrorIs(t, err, db.ErrInvalidRecurrence)
	assert.Contains(t, err.Error(), `template_metadata "timezone"`)

	assert.NoError(t, ValidateRecurrenceTemplate(
		"Review",
		jsontext.Value(`{"timezone":"America/New_York","custom":{"enabled":true}}`),
	))
}

func TestComposeRecurrenceIssueMetadataStampsScheduleTimezone(t *testing.T) {
	value, err := ComposeRecurrenceIssueMetadata(
		jsontext.Value(`{"kind":"weekly","timezone":"Not/AZone","scheduled_on":"not-a-date"}`),
		"2026-05-18",
		"America/New_York",
	)
	require.NoError(t, err)
	assert.JSONEq(t, `{
		"kind":"weekly",
		"scheduled_on":"2026-05-18",
		"timezone":"America/New_York"
	}`, string(value))

	value, err = ComposeRecurrenceIssueMetadata(
		jsontext.Value(`{"scheduled_on":"2026-05-18T08:00"}`), "2026-05-18", "UTC")
	require.NoError(t, err)
	assert.JSONEq(t, `{"scheduled_on":"2026-05-18","timezone":"UTC"}`, string(value))
}

func TestComposeExistingRecurrenceIssueMetadata(t *testing.T) {
	for _, tc := range []struct{ name, saved, want string }{
		{"same day", `"2026-05-18T08:00"`, "2026-05-18T08:00"},
		{"escaped colon", `"2026-05-18T08\u003a00"`, "2026-05-18T08:00"},
		{"another day", `"2026-05-19T17:00"`, "2026-05-18"},
		{"UTC next day", `"2026-05-19T01:00:00Z"`, "2026-05-18"},
		{"UTC same day", `"2026-05-18T12:00:00Z"`, "2026-05-18T12:00:00Z"},
		{"UTC previous day in New York", `"2026-05-18T01:00:00Z"`, "2026-05-18T10:00:00[Asia/Tokyo]"},
		{"previous day in New York", `"2026-05-18T01:00[Europe/Paris]"`, "2026-05-18T01:00[Europe/Paris]"},
		{"Tokyo morning", `"2026-05-18T07:00[Asia/Tokyo]"`, "2026-05-18T07:00[Asia/Tokyo]"},
		{"zoned date", `"2026-05-18[Asia/Tokyo]"`, "2026-05-18"},
		{"unreadable", `"invalid"`, "2026-05-18"},
		{"null", `null`, "2026-05-18"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			value, err := ComposeExistingRecurrenceIssueMetadata(
				jsontext.Value(`{"scheduled_on":`+tc.saved+`,"timezone":"Asia/Tokyo"}`),
				"2026-05-18", "America/New_York", "UTC",
			)
			require.NoError(t, err)
			assert.JSONEq(t, `{"scheduled_on":"`+tc.want+`","timezone":"America/New_York"}`, string(value))
		})
	}
}

func TestComposeRecurrenceIssueMetadataDefensivelyRejectsInvalidReservedValue(t *testing.T) {
	_, err := ComposeRecurrenceIssueMetadata(
		jsontext.Value(`{"deadline_on":"not-a-date"}`),
		"2026-05-18",
		"America/New_York",
	)
	require.Error(t, err)
	assert.ErrorIs(t, err, db.ErrInvalidRecurrence)
}

func TestRecurrencePRState(t *testing.T) {
	saved := jsontext.Value(`{"work.pr_state":"approved","work.attention":"ok"}`)
	assert.NoError(t, ValidateRecurrenceTemplatePatch("Review", saved, nil))
	assert.ErrorIs(t, ValidateRecurrenceTemplatePatch("Review", saved, &saved), db.ErrInvalidRecurrence)
	value, err := ComposeRecurrenceIssueMetadata(saved, "2026-11-23", "UTC")
	require.NoError(t, err)
	assert.JSONEq(t, `{"work.attention":"ok","scheduled_on":"2026-11-23","timezone":"UTC"}`, string(value))
	assert.JSONEq(t, `{"work.pr_state":"approved","work.attention":"ok"}`, string(saved))
	value, err = ComposeRecurrenceIssueMetadata(jsontext.Value(`{"work.pr_state":"open","work.attention":"working"}`), "2026-11-23", "UTC")
	require.NoError(t, err)
	assert.JSONEq(t, `{"work.pr_state":"open","scheduled_on":"2026-11-23","timezone":"UTC"}`, string(value))
}

func TestComposeRecurrenceMetadataPreservesLegacyAttention(t *testing.T) {
	value, err := ComposeRecurrenceIssueMetadata(jsontext.Value(`{"work.attention":"stuck"}`), "2026-11-23", "UTC")
	require.NoError(t, err)
	assert.JSONEq(t, `{"work.attention":"stuck","scheduled_on":"2026-11-23","timezone":"UTC"}`, string(value))
}

func TestValidateRecurrenceTemplatePatchSkipsOnlySavedLegacyAttention(t *testing.T) {
	assert.ErrorIs(t, ValidateRecurrenceTemplatePatch("Review", jsontext.Value(`{"work.attention":"working","someday":"yes"}`), nil), db.ErrInvalidRecurrence)
}
