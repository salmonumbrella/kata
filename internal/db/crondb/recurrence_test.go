package crondb

import (
	"encoding/json/jsontext"
	"testing"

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
}

func TestComposeRecurrenceChecklistLifecycle(t *testing.T) {
	const original = `[{"id":"01ARZ3NDEKTSV4RRFFQ69G5FAV","text":"Done","done":true},{"id":"01ARZ3NDEKTSV4RRFFQ69G5FAW","text":"Optional","done":false,"skipped":true,"extra":"keep"},{"id":"01ARZ3NDEKTSV4RRFFQ69G5FAX","text":"Pending","done":false,"skipped":false}]`
	const reset = `[{"id":"01ARZ3NDEKTSV4RRFFQ69G5FAV","text":"Done","done":false},{"id":"01ARZ3NDEKTSV4RRFFQ69G5FAW","text":"Optional","done":false,"extra":"keep"},{"id":"01ARZ3NDEKTSV4RRFFQ69G5FAX","text":"Pending","done":false,"skipped":false}]`
	const fixture = `{"checklist":` + original + `,"other":"keep"}`
	want := func(items string) string {
		return `{"scheduled_on":"2026-11-23","timezone":"UTC","other":"keep","checklist":` + items + `}`
	}
	raw := jsontext.Value(fixture)
	value, err := ComposeRecurrenceIssueMetadata(raw, "2026-11-23", "UTC")
	require.NoError(t, err)
	assert.JSONEq(t, want(reset), string(value))
	assert.JSONEq(t, fixture, string(raw))
	value, err = ComposeExistingRecurrenceIssueMetadata(raw, "2026-11-23", "UTC")
	require.NoError(t, err)
	assert.JSONEq(t, want(original), string(value))
	assert.Equal(t, fixture, string(raw))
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
