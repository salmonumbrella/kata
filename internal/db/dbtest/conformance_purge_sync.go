package dbtest

import (
	"encoding/json/jsontext"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func checkPurgeSyncSources(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "purge-sync")
	require.NoError(t, err)
	binding, err := store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{
		ProjectID: project.ID, Provider: "github", SourceKey: "github:1", RemoteID: "1",
		DisplayName: "example-org/example-repo", Config: jsontext.Value(`{}`), IntervalSeconds: 60,
	})
	require.NoError(t, err)
	at := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)
	batch := db.ImportBatchParams{
		ProjectID: project.ID, Source: binding.SourceKey, Actor: "github-sync", SourceOwnsContent: true,
		Items: []db.ImportItem{{ExternalID: "issue-id:1", Title: "Report", Author: "user-a", Status: "open", CreatedAt: at, UpdatedAt: at}},
	}
	purge := func() db.PurgeLog {
		t.Helper()
		mapping, err := store.ImportMappingBySource(ctx, project.ID, binding.SourceKey, "issue", batch.Items[0].ExternalID)
		require.NoError(t, err)
		require.NotNil(t, mapping.IssueID)
		log, err := store.PurgeIssue(ctx, *mapping.IssueID, "worker", nil)
		require.NoError(t, err)
		return log
	}
	_, _, err = store.ImportBatch(ctx, batch)
	require.NoError(t, err)
	log := purge()
	batch.Items[0].UpdatedAt = at.Add(time.Hour)
	result, _, err := store.ImportBatch(ctx, batch)
	require.NoError(t, err)
	require.Equal(t, 1, result.Created)
	require.Equal(t, "github (example-org/example-repo)", log.SyncedWith)

	_, err = store.DisableIssueSyncBindingByID(ctx, binding.ID)
	require.NoError(t, err)
	require.Empty(t, purge().SyncedWith)
	return nil
}
