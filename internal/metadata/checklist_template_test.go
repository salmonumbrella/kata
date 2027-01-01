package metadata

import (
	"encoding/json/v2"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestChecklistTemplateExpandedLimit(t *testing.T) {
	const limit = 256 * 1024
	sample, err := json.Marshal([]ChecklistItem{{ID: strings.Repeat("0", 26), Text: new("x"), Done: new(false)}})
	require.NoError(t, err)
	text := strings.Repeat("x", limit-len(sample)+1)
	require.NoError(t, ValidateChecklistTemplate([]string{text}, limit))
	require.Error(t, ValidateChecklistTemplate([]string{text + "x"}, limit))
	raw, err := MaterializeChecklistTemplate([]string{text})
	require.NoError(t, err)
	require.Len(t, raw, limit)
	items, err := ParseChecklist(raw)
	require.NoError(t, err)
	require.Len(t, items, 1)
	require.False(t, *items[0].Done)
	require.Equal(t, text, *items[0].Text)
}

func TestChecklistTemplateRejectsNUL(t *testing.T) {
	steps := []string{"Count\x00inventory"}
	require.ErrorContains(t, ValidateChecklistTemplate(steps, 256*1024), "NUL")
	_, err := MaterializeChecklistTemplate(steps)
	require.ErrorContains(t, err, "NUL")
}
