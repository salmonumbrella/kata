package dbtest

import (
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func checkIssueMirrorQueue(t *testing.T, store db.Storage, backend Backend) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	b, err := store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{
		ProjectID: project.ID, Provider: "notion", SourceKey: "notion:example", RemoteID: "example",
		DisplayName: "Example", Config: []byte(`{"status_sync":"two-way"}`), IntervalSeconds: 60,
	})
	require.NoError(t, err)
	now := time.Now().UTC().Truncate(time.Millisecond)
	_, claimed, err := store.ClaimIssueSyncBinding(ctx, b.ID, b.Provider, now, now.Add(-time.Hour))
	require.NoError(t, err)
	require.True(t, claimed)
	batch := db.ImportBatchParams{
		ProjectID: project.ID, Source: b.SourceKey, Actor: "sync",
		IssueSyncGuard:     &db.IssueSyncImportGuard{BindingID: b.ID, Provider: b.Provider, StartedAt: now},
		MirrorDestinations: []string{"todoist:tasks", "github:example"},
		Items: []db.ImportItem{
			{ExternalID: "task", Title: "Original", Author: "worker", Status: "open", CreatedAt: now, UpdatedAt: now},
			{ExternalID: "done", Title: "Done", Author: "worker", Status: "closed", CreatedAt: now, UpdatedAt: now, ClosedAt: &now, ClosedReason: new("done")},
		},
	}
	queue := backend.OpenSame(t, store).(db.IssueMirrorStore)
	list := func(limit int) []db.IssueMirror {
		work, err := queue.ListIssueMirrors(ctx, project.ID, limit, nil)
		require.NoError(t, err)
		return work
	}
	// Link reconciliation fails after creation. Neither issue nor intent may survive.
	batch.Items[0].Links = []db.ImportLink{{Type: "related", TargetExternalID: "missing"}}
	_, _, err = store.ImportBatch(ctx, batch)
	require.ErrorIs(t, err, db.ErrNotFound)
	require.Empty(t, list(10))
	batch.Items[0].Links = nil
	result, _, err := store.ImportBatch(ctx, batch)
	require.NoError(t, err)
	require.Equal(t, 2, result.Created)
	mapping, err := store.ImportMappingBySource(ctx, project.ID, b.SourceKey, "issue", "task")
	require.NoError(t, err)
	require.NotNil(t, mapping.IssueID)
	issue, err := store.IssueByID(ctx, *mapping.IssueID)
	require.NoError(t, err)
	first := db.IssueMirror{ProjectID: project.ID, ProjectUID: project.UID, IssueID: issue.ID, IssueUID: issue.UID,
		SourceKey: b.SourceKey, DestinationKey: "github:example", Title: "Original"}
	second := first
	second.DestinationKey = "todoist:tasks"
	require.Len(t, list(1), 1)
	require.ElementsMatch(t, []db.IssueMirror{first, second}, list(10))
	// Paused destinations and closed issues are retained for a later run
	// without consuming a delivery slot.
	routes := map[string][]string{b.SourceKey: {second.DestinationKey}}
	ready, err := queue.ListIssueMirrors(ctx, project.ID, 1, routes)
	require.NoError(t, err)
	require.Equal(t, []db.IssueMirror{second}, ready)
	_, _, _, err = store.CloseIssue(ctx, issue.ID, "done", "worker", "Done locally", nil)
	require.NoError(t, err)
	ready, err = queue.ListIssueMirrors(ctx, project.ID, 1, routes)
	require.NoError(t, err)
	require.Empty(t, ready)
	_, _, _, err = store.ReopenIssue(ctx, issue.ID, "worker")
	require.NoError(t, err)
	ready, err = queue.ListIssueMirrors(ctx, project.ID, 1, routes)
	require.NoError(t, err)
	require.Equal(t, []db.IssueMirror{second}, ready)
	require.NoError(t, queue.ClearIssueMirror(ctx, first))
	batch.Items[0].Title = "Later edit"
	batch.Items[0].UpdatedAt = now.Add(time.Minute)
	_, _, err = store.ImportBatch(ctx, batch)
	require.NoError(t, err)
	require.Equal(t, []db.IssueMirror{second}, list(10))

	// Local work must neither leak out of a backup nor be injected by one.
	key := db.IssueMirrorMetaKey(project.UID, issue.UID, second.DestinationKey)
	records, err := CollectImportRecords(ctx, store, db.ExportFilter{})
	require.NoError(t, err)
	for _, record := range records {
		if meta, ok := record.(*db.MetaKV); ok {
			require.NotEqual(t, key, meta.Key)
		}
	}
	raw, err := json.Marshal(second)
	require.NoError(t, err)
	restored := backend.Open(t)
	t.Cleanup(func() { require.NoError(t, restored.Close()) })
	records = append(records, &db.MetaKV{Key: key, Value: string(raw)})
	require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{NewInstance: true}))
	work, err := restored.(db.IssueMirrorStore).ListIssueMirrors(ctx, project.ID, 10, nil)
	require.NoError(t, err)
	require.Empty(t, work)

	// Purging one issue preserves other queued work. A project purge must
	// remove the underlying rows even when the project can no longer be listed.
	batch.Items = batch.Items[:1]
	batch.Items[0].ExternalID = "other"
	_, _, err = store.ImportBatch(ctx, batch)
	require.NoError(t, err)
	_, err = store.PurgeIssue(ctx, issue.ID, "worker", nil)
	require.NoError(t, err)
	remaining := list(10)
	require.Len(t, remaining, 2)
	for _, m := range remaining {
		require.NotEqual(t, issue.UID, m.IssueUID)
	}
	_, _, err = store.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: project.ID, Actor: "worker", Force: true})
	require.NoError(t, err)
	_, err = store.PurgeProject(ctx, db.PurgeProjectParams{ProjectID: project.ID, Actor: "worker"})
	require.NoError(t, err)
	for _, m := range remaining {
		var count int
		key := db.IssueMirrorMetaKey(project.UID, m.IssueUID, m.DestinationKey)
		require.NoError(t, store.(db.Transaction).QueryRowContext(ctx, `SELECT COUNT(*) FROM meta WHERE key=$1`, key).Scan(&count))
		require.Zero(t, count)
	}
	return nil
}
