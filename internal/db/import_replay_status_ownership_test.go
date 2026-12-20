package db_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestReplayStatusMappingOwnershipWithoutPendingIntent(t *testing.T) {
	issueID := int64(1)
	issue := &db.IssueExport{ID: issueID, ProjectID: 2, UID: "01HZZZZZZZZZZZZZZZZZZZZZ11"}
	github := &db.IssueSyncBindingExport{ProjectID: 2, Provider: "github", SourceKey: "github:example"}
	notion := &db.IssueSyncBindingExport{ProjectID: 2, Provider: "notion", SourceKey: "notion:example"}
	owner := db.ImportMappingExport{ProjectID: 2, Source: github.SourceKey, ObjectType: "issue", IssueID: &issueID, ExternalID: "1"}
	link := db.ImportMappingExport{ProjectID: 2, Source: notion.SourceKey, ObjectType: "issue", IssueID: &issueID, ExternalID: "2", StatusOnly: true}
	base := []db.ImportRecord{issue, github, notion}
	t.Run("one owner and a distinct link", func(t *testing.T) {
		require.NoError(t, db.ValidateImportRecords(append(base, &owner, &link)))
	})
	t.Run("unrelated legacy mapping", func(t *testing.T) {
		legacy := owner
		legacy.Source = "legacy:example"
		require.NoError(t, db.ValidateImportRecords(append(base, &owner, &link, &legacy)))
	})
	t.Run("duplicate source and issue", func(t *testing.T) {
		duplicate := link
		duplicate.Source = owner.Source
		require.Error(t, db.ValidateImportRecords(append(base, &owner, &duplicate)))
	})
	t.Run("duplicate source without a surviving binding", func(t *testing.T) {
		duplicate := link
		duplicate.StatusOnly = false
		duplicate.ExternalID = "3"
		require.Error(t, db.ValidateImportRecords([]db.ImportRecord{issue, &link, &duplicate}))
	})
	t.Run("two content owners", func(t *testing.T) {
		duplicate := link
		duplicate.StatusOnly = false
		require.Error(t, db.ValidateImportRecords(append(base, &owner, &duplicate)))
	})
	t.Run("link points to another project", func(t *testing.T) {
		invalid := link
		invalid.ProjectID = 3
		require.Error(t, db.ValidateImportRecords(append(base, &invalid)))
	})
}
