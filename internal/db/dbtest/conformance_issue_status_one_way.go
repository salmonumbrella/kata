package dbtest

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func checkIssueStatusOneWayClose(t *testing.T, _ db.Storage, backend Backend) error {
	for _, tc := range []struct {
		name                       string
		adopt, edit, reopen, stuck bool
	}{
		{name: "unread close"},
		{name: "already stuck in one-way", stuck: true},
		{name: "later edit", edit: true},
		{name: "pending reopen", reopen: true},
		{name: "pending reopen then edit", reopen: true, edit: true},
		{name: "adopted closed", adopt: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			store := backend.Open(t)
			t.Cleanup(func() { require.NoError(t, store.Close()) })
			project, err := store.CreateProject(ctx, "example-project")
			require.NoError(t, err)
			bind := func(config string) db.IssueSyncBinding {
				b, err := store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{
					ProjectID: project.ID, Provider: "notion", SourceKey: "notion:example-source",
					RemoteID: "example-source", DisplayName: "Example", Config: []byte(config), IntervalSeconds: 60,
				})
				require.NoError(t, err)
				return b
			}
			const twoWay = `{"status_sync":"two-way"}`
			b := bind(twoWay)
			at := time.Now().UTC().Truncate(time.Millisecond).Add(-time.Hour)
			remote := publicationRemote()
			batch := db.ImportBatchParams{ProjectID: project.ID, Source: b.SourceKey, Actor: "notion-sync",
				SourceOwnsContent: true, ManageStatusSeparately: true,
				Items: []db.ImportItem{{ExternalID: remote.ExternalID, Title: "Task", Author: "worker", Status: "open", CreatedAt: at, UpdatedAt: at}},
			}
			item := &batch.Items[0]
			start := func() {
				at = at.Add(time.Minute)
				_, ok, err := store.ClaimIssueSyncBinding(ctx, b.ID, b.Provider, at, at.Add(-time.Hour))
				require.NoError(t, err)
				require.True(t, ok)
				batch.IssueSyncGuard = &db.IssueSyncImportGuard{BindingID: b.ID, Provider: b.Provider, StartedAt: at}
			}
			finish := func() {
				_, err := store.RecordIssueSyncSuccess(ctx, db.IssueSyncSuccessParams{BindingID: b.ID, StartedAt: at, At: at, CursorAt: at})
				require.NoError(t, err)
			}
			pull := func() []db.Event {
				_, events, err := store.ImportBatch(ctx, batch)
				require.NoError(t, err)
				return events
			}
			if !tc.adopt {
				start()
				pull()
				finish()
			}
			closed := at.Add(time.Second)
			item.Status, item.UpdatedAt, item.ClosedAt = "closed", closed, &closed
			item.ClosedAtFromEdit = tc.edit
			if tc.adopt {
				issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: item.Title, Author: "worker"})
				require.NoError(t, err)
				p := store.(db.IssuePublicationStore)
				_, err = store.DisableIssueSyncBindingByID(ctx, b.ID)
				require.NoError(t, err)
				claim := claimPublication(t, p, project.ID, issue.ID, true)
				remote.Status, remote.RawStatus, remote.Version = "closed", new("done"), closed
				remote.SourceUpdatedAt, remote.SourceSnapshot = &closed, db.SnapshotImport(batch, *item)
				_, _, err = p.AttachIssuePublication(ctx, db.IssuePublicationAttach{Guard: claim.Guard, Remote: remote, Actor: "worker"})
				require.NoError(t, err)
				require.NoError(t, p.ReleaseIssuePublication(ctx, claim.Guard))
				b = bind(twoWay)
			}
			start()
			pull()
			if !tc.adopt {
				require.Empty(t, pull(), "unchanged two-way import")
			}
			m, err := store.ImportMappingBySource(ctx, project.ID, b.SourceKey, "issue", item.ExternalID)
			require.NoError(t, err)
			issue, err := store.IssueByID(ctx, *m.IssueID)
			require.NoError(t, err)
			require.Equal(t, "open", issue.Status)
			if tc.reopen {
				changed, _, err := store.(db.IssueStatusWriter).ObserveIssueStatus(ctx, db.IssueStatusObservationParams{
					Guard: *batch.IssueSyncGuard, MappingID: m.ID, ExternalID: item.ExternalID, IssueUID: issue.UID,
					Observation: db.IssueStatusObservation{Raw: new("done"), Version: closed}, Status: "closed",
				})
				require.NoError(t, err)
				require.True(t, changed)
				_, _, _, err = store.ReopenIssue(ctx, issue.ID, "worker")
				require.NoError(t, err)
			}
			finish()
			b, err = store.IssueSyncBindingByID(ctx, b.ID)
			require.NoError(t, err)
			require.NotNil(t, b.LastCursorAt)
			if tc.stuck {
				// Older versions changed the mode but kept the snapshot and cursor.
				sqlStore := store.(interface {
					ExecContext(context.Context, string, ...any) (sql.Result, error)
				})
				_, err = sqlStore.ExecContext(ctx, `UPDATE issue_sync_bindings SET config_json='{"status_sync":"one-way"}' WHERE id=$1`, b.ID)
				require.NoError(t, err)
				batch.ManageStatusSeparately = false
				start()
				require.Empty(t, pull())
				finish()
				bind(twoWay)
			}
			switched := bind(`{"status_sync":"one-way"}`)
			want := "closed"
			if tc.reopen {
				want = "open"
				require.Equal(t, b.LastCursorAt, switched.LastCursorAt)
			} else {
				assert.Nil(t, switched.LastCursorAt)
			}
			if tc.edit {
				item.Title, item.UpdatedAt = "Edited task", time.Now().UTC().Add(time.Minute)
				item.ClosedAt = &item.UpdatedAt
			}
			batch.ManageStatusSeparately = false
			start()
			pull()
			issue, err = store.IssueByID(ctx, issue.ID)
			require.NoError(t, err)
			require.Equal(t, want, issue.Status)
			require.Equal(t, item.Title, issue.Title)
		})
	}
	return nil
}
