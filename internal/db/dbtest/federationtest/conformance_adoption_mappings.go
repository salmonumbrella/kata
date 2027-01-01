package federationtest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/db/dbtest/adoption"
)

func adoptionHelpers(backend dbtest.Backend) adoption.Helpers {
	return adoption.Helpers{
		Open:          backend.Open,
		PortableEvent: dbtest.PortableNativeEvent,
		PushBaseline:  pushRepeatedImportBaseline,
		LabelNames:    dbtest.ImportLabelNames,
	}
}

func withAdoptionHelpers(check func(*testing.T, db.Storage, adoption.Helpers) error) func(*testing.T, db.Storage, dbtest.Backend) error {
	return func(t *testing.T, source db.Storage, backend dbtest.Backend) error {
		return check(t, source, adoptionHelpers(backend))
	}
}

func checkAdoptRoamLink(t *testing.T, source db.Storage, backend dbtest.Backend) error {
	ctx := t.Context()
	f, err := dbtest.CreateIssueFixture(ctx, source, "spoke-project", "Existing issue", "worker", nil)
	require.NoError(t, err)
	params := db.UpsertIssueSyncBindingParams{ProjectID: f.Project.ID, Provider: "roam-research", SourceKey: "roam-research:notes", RemoteID: "notes", DisplayName: "Notes", Config: []byte(`{"status_sync":"outbound"}`), IntervalSeconds: 60}
	b, err := source.UpsertIssueSyncBinding(ctx, params)
	require.NoError(t, err)
	_, err = dbtest.CreateStatusMapping(ctx, source, f, b, "block")
	require.NoError(t, err)
	_, err = source.DisableIssueSyncBindingByID(ctx, b.ID)
	require.NoError(t, err)
	hub, target, _, _ := adoptionHelpers(backend).Push(t, source, f.Project)
	issue, err := hub.IssueByUID(ctx, f.Issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	params.ProjectID = target.ID
	_, err = hub.UpsertIssueSyncBinding(ctx, params)
	require.NoError(t, err)
	m, _, err := hub.(db.IssueStatusLinkStore).UnlinkIssueStatus(ctx, db.IssueStatusLinkParams{ProjectID: target.ID, ProjectUID: target.UID, IssueID: issue.ID, IssueUID: issue.UID, Actor: "worker", StaleBefore: time.Now().Add(-time.Hour)})
	require.NoError(t, err)
	require.Equal(t, "block", m.ExternalID)
	return nil
}
