package jirasync

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBuildImportBatchStatusAndStableIdentity(t *testing.T) {
	c := Config{BaseURL: "https://jira.example", ProjectID: "10000"}
	var issue Issue
	require.NoError(t, json.Unmarshal([]byte(`{"id":"101","key":"EXAMPLE-1","fields":{"project":{"id":"10000"},"summary":"An issue","description":"Example text","created":"2026-01-01T00:00:00.000+0000","updated":"2026-01-02T00:00:00.000+0000","status":{"id":"11","statusCategory":{"key":"done"}}}}`), &issue))
	first, err := BuildImportBatch(c, c.BaseURL, []Issue{issue})
	require.NoError(t, err)
	require.Len(t, first.Items, 1)
	require.Equal(t, "closed", first.Items[0].Status)
	require.Equal(t, "done", *first.Items[0].ClosedReason)
	require.Contains(t, first.Items[0].Body, "https://jira.example/browse/EXAMPLE-1")
	issue.Key = "OTHER-9"
	issue.Fields.Status.Category.Key = "indeterminate"
	second, err := BuildImportBatch(c, c.BaseURL, []Issue{issue})
	require.NoError(t, err)
	require.Equal(t, first.Items[0].ExternalID, second.Items[0].ExternalID)
	require.Equal(t, "open", second.Items[0].Status)
	c.TitlePrefix = true
	issue.Fields.Status.Category.Key = "undefined"
	third, err := BuildImportBatch(c, c.BaseURL, []Issue{issue})
	require.NoError(t, err)
	require.Equal(t, "open", third.Items[0].Status)
	require.Equal(t, "[Jira OTHER-9] An issue", third.Items[0].Title)
	require.Equal(t, []string{"jira"}, first.Items[0].Labels)
	require.Equal(t, []string{"jira"}, third.ReconcileLabelsForUnchanged[third.Items[0].ExternalID])
}

func TestBuildImportBatchRejectsInvalidStatusID(t *testing.T) {
	c := Config{BaseURL: "https://jira.example", ProjectID: "10000"}
	var issue Issue
	require.NoError(t, json.Unmarshal([]byte(`{"id":"101","key":"EXAMPLE-1","fields":{"project":{"id":"10000"},"summary":"Issue","created":"2026-01-01T00:00:00Z","updated":"2026-01-01T00:00:00Z","status":{"id":"11","statusCategory":{"key":"done"}}}}`), &issue))
	t.Run("missing category", func(t *testing.T) {
		bad := issue
		bad.Fields.Status.Category.Key = ""
		_, err := BuildImportBatch(c, c.BaseURL, []Issue{bad})
		require.ErrorContains(t, err, "category")
	})
	for _, tc := range []struct{ name, id, message string }{
		{"missing", "", "missing Jira status ID"},
		{"spaces", " 11", "invalid Jira status ID"},
		{"control", "11\n12", "invalid Jira status ID"},
		{"oversized", strings.Repeat("x", 129), "invalid Jira status ID"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := issue
			bad.ID = "102"
			bad.Fields.Status.ID = tc.id
			batch, err := BuildImportBatch(c, c.BaseURL, []Issue{issue, bad})
			require.ErrorContains(t, err, tc.message)
			require.Empty(t, batch.Items, "a bad status must reject the entire batch")
		})
	}
}

func TestBuildImportBatchExpanded(t *testing.T) {
	c := Config{BaseURL: "https://jira.example", ProjectID: "10000"}
	rows := make([]Issue, 64)
	description := strings.Repeat("x", (1<<20)-1024)
	for i := range rows {
		row := &rows[i]
		row.ID = strconv.Itoa(i + 1)
		row.Key = "ABC-" + row.ID
		row.Fields.Summary = &row.Key
		row.Fields.Description = &description
		row.Fields.Created = "2026-01-01T00:00:00Z"
		row.Fields.Updated = row.Fields.Created
		row.Fields.Status.ID = "1"
		row.Fields.Status.Category.Key = "new"
	}
	_, err := BuildImportBatch(c, c.BaseURL+"/"+strings.Repeat("a", 1024), rows)
	require.NoError(t, err)
}
