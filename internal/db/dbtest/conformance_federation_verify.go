package dbtest

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func checkFederationVerify(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "spoke-project")
	if err != nil {
		return err
	}
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
		HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true,
	})
	if err != nil {
		return err
	}

	// Retain a pulled snapshot without applying it to the local projection.
	issueUID := mustUID(t)
	payload := IssueDocument(t, issueUID, jsontext.Value(`{"title":"Retained title"}`))
	event := newRemoteEvent(t, project, &issueUID, "issue.snapshot", "worker", mustUID(t), 201, payload)
	inserted, err := store.InsertRemoteEvent(ctx, project.ID, event)
	if err != nil {
		return err
	}
	require.True(t, inserted)

	denied := errors.New("project access denied")
	report, err := store.VerifyFederation(ctx, project.ID, false, true, func(context.Context, int64) error { return denied })
	require.ErrorIs(t, err, denied)
	require.Zero(t, report)
	allow := func(_ context.Context, id int64) error {
		if id != project.ID {
			return denied
		}
		return nil
	}
	report, err = store.VerifyFederation(ctx, project.ID, false, false, allow)
	if err != nil {
		return err
	}
	require.Equal(t, []string{project.Name}, report.Projects)
	require.Contains(t, report.Drift, "issues")
	require.False(t, report.Repaired)
	_, err = store.IssueByUID(ctx, issueUID, db.IncludeDeletedYes)
	require.ErrorIs(t, err, db.ErrNotFound)

	fixed, err := store.VerifyFederation(ctx, project.ID, false, true, allow)
	if err != nil {
		return err
	}
	require.Equal(t, report.Drift, fixed.Drift)
	require.True(t, fixed.Repaired)
	issue, err := store.IssueByUID(ctx, issueUID, db.IncludeDeletedYes)
	if err != nil {
		return err
	}
	require.Equal(t, "Retained title", issue.Title)

	again, err := store.VerifyFederation(ctx, project.ID, false, true, allow)
	if err != nil {
		return err
	}
	require.Empty(t, again.Drift)
	require.False(t, again.Repaired)
	return nil
}
