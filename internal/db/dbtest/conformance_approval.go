package dbtest

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func checkIssueApproval(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "approval-project")
	if err != nil {
		return err
	}
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "spec", Author: "author"})
	if err != nil {
		return err
	}
	originalRevision := issue.Revision
	wrong := originalRevision - 1
	_, err = store.ApproveIssue(ctx, db.ApproveIssueParams{IssueID: issue.ID, Actor: "reviewer", IfMatchRev: &wrong})
	var conflict *db.RevisionConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("stale approval revision error = %v, want RevisionConflictError", err)
	}
	if _, err = store.ApproveIssue(ctx, db.ApproveIssueParams{IssueID: issue.ID, Actor: "reviewer", IfMatchRev: &originalRevision}); err != nil {
		return err
	}
	approved, err := store.IssueByID(ctx, issue.ID)
	if err != nil {
		return err
	}
	require.Equal(t, originalRevision+1, approved.Revision)
	metadata := map[string]jsontext.Value{}
	require.NoError(t, json.Unmarshal([]byte(approved.Metadata), &metadata))
	require.Equal(t, jsontext.Value(`"reviewer"`), metadata["approval.by"])
	require.Equal(t, jsontext.Value("false"), metadata["approval.stale"])
	require.Equal(t, jsontext.Value(fmt.Sprintf("%d", approved.Revision)), metadata["approval.revision"])
	rows, err := store.ReadyIssues(ctx, project.ID, 0, db.ReadyIssuesFilter{Approved: true})
	if err != nil {
		return err
	}
	require.Len(t, rows, 1)
	newTitle := "changed spec"
	if _, err = store.EditIssueAtomic(ctx, db.EditIssueAtomicParams{IssueID: issue.ID, Actor: "author", Title: &newTitle}); err != nil {
		return err
	}
	rows, err = store.ReadyIssues(ctx, project.ID, 0, db.ReadyIssuesFilter{Approved: true})
	if err != nil {
		return err
	}
	require.Empty(t, rows)
	updated, err := store.IssueByID(ctx, issue.ID)
	if err != nil {
		return err
	}
	metadata = map[string]jsontext.Value{}
	require.NoError(t, json.Unmarshal([]byte(updated.Metadata), &metadata))
	require.Equal(t, jsontext.Value("true"), metadata["approval.stale"])
	currentRevision := updated.Revision
	if _, err = store.ApproveIssue(ctx, db.ApproveIssueParams{IssueID: issue.ID, Actor: "reviewer", IfMatchRev: &currentRevision}); err != nil {
		return err
	}
	legacyTitle := "legacy edit"
	_, staleEvent, changed, err := store.EditIssue(ctx, db.EditIssueParams{IssueID: issue.ID, Actor: "author", Title: &legacyTitle})
	if err != nil {
		return err
	}
	require.True(t, changed)
	require.NotNil(t, staleEvent)
	rows, err = store.ReadyIssues(ctx, project.ID, 0, db.ReadyIssuesFilter{Approved: true})
	if err != nil {
		return err
	}
	require.Empty(t, rows)
	return nil
}
