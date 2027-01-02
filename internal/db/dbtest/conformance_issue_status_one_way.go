package dbtest

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

const (
	oneWayConfig = `{"status_sync":"one-way"}`
	twoWayConfig = `{"status_sync":"two-way"}`
)

func checkIssueStatusOneWayClose(t *testing.T, _ db.Storage, backend Backend) error {
	t.Run("unchanged task keeps local owner", func(t *testing.T) {
		f := newOneWayTask(t, backend)
		f.batch.SourceOwnsOwner = true
		f.missClose()
		_, err := f.store.ClaimOwner(t.Context(), db.ClaimOwnerParams{IssueID: f.issue().ID, Actor: "worker", Now: time.Now()})
		require.NoError(t, err)
		f.switchBack()
		f.sync()
		require.Equal(t, new("worker"), f.expect("closed").Owner)
		require.False(t, f.mapping().SourceSnapshot.ClosedBeforeAttach)
	})
	t.Run("local close after switch", func(t *testing.T) {
		f := newOneWayTask(t, backend)
		f.missClose()
		f.switchBack()
		f.closeLocally()
		f.sync()
		require.Equal(t, new("wontfix"), f.expect("closed").ClosedReason)
	})
	t.Run("later edit", func(t *testing.T) {
		f := newOneWayTask(t, backend)
		f.item.ClosedAtFromEdit = true
		f.missClose()
		f.switchBack()
		f.edit()
		f.sync()
		f.expect("closed")
	})
	t.Run("reopened after switch then edited without close time", func(t *testing.T) {
		f := newOneWayTask(t, backend)
		f.item.ClosedAtFromEdit = true
		f.missClose()
		f.switchBack()
		f.closeLocally()
		f.reopen()
		f.edit()
		f.sync()
		f.expect("open")
	})
	t.Run("reopen survives repeated switches and imports", func(t *testing.T) {
		f := newOneWayTask(t, backend)
		f.missClose()
		f.switchBack()
		f.closeLocally()
		f.reopen()
		before, err := f.store.MaxEventID(t.Context())
		require.NoError(t, err)
		f.sync()
		f.bind(twoWayConfig)
		f.switchBack()
		f.sync()
		f.sync()
		f.expect("open")
		after, err := f.store.MaxEventID(t.Context())
		require.NoError(t, err)
		require.Equal(t, before, after)
	})
	t.Run("earlier reopen then edit without close time", func(t *testing.T) {
		f := newOneWayTask(t, backend)
		f.reopenBeforeTwoWay()
		f.item.ClosedAtFromEdit = true
		f.edit()
		f.sync()
		f.switchBack()
		require.Empty(t, f.sync())
		f.expect("open")
	})
	t.Run("real close after earlier reopen", func(t *testing.T) {
		f := newOneWayTask(t, backend)
		f.reopenBeforeTwoWay()
		f.finishTask(time.Now().UTC().Add(time.Minute))
		f.sync()
		f.expect("open")
		saved := f.mapping().SourceSnapshot.State
		f.switchBack()
		require.Equal(t, saved, f.mapping().SourceSnapshot.State)
		f.sync()
		f.expect("closed")
	})
	t.Run("pending reopen", func(t *testing.T) {
		f := newOneWayTask(t, backend)
		f.item.ClosedAtFromEdit = true
		f.missClose()
		f.start()
		m := f.mapping()
		changed, _, err := f.store.(db.IssueStatusWriter).ObserveIssueStatus(t.Context(), db.IssueStatusObservationParams{
			Guard: *f.batch.IssueSyncGuard, MappingID: m.ID, ExternalID: f.item.ExternalID, IssueUID: f.issue().UID,
			Observation: db.IssueStatusObservation{Raw: new("done"), Version: *f.item.ClosedAt}, Status: "closed",
		})
		require.NoError(t, err)
		require.True(t, changed)
		f.reopen()
		f.finish()
		require.NotNil(t, f.bind(oneWayConfig).LastCursorAt)
		f.edit()
		f.sync()
		f.expect("open")
	})
	t.Run("already stuck in one-way", func(t *testing.T) {
		f := newOneWayTask(t, backend)
		f.missClose()
		// Older versions changed the mode but kept the snapshot and cursor.
		sqlStore := f.store.(interface {
			ExecContext(context.Context, string, ...any) (sql.Result, error)
		})
		_, err := sqlStore.ExecContext(t.Context(), `UPDATE issue_sync_bindings SET config_json='{"status_sync":"one-way"}' WHERE id=$1`, f.binding.ID)
		require.NoError(t, err)
		f.batch.ManageStatusSeparately = false
		require.Empty(t, f.sync())
		f.bind(twoWayConfig)
		f.switchBack()
		f.sync()
		f.expect("closed")
	})
	t.Run("adopted closed", func(t *testing.T) {
		f := newOneWayTask(t, backend)
		ctx := t.Context()
		projectID := f.batch.ProjectID
		issue, _, err := f.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: projectID, Title: f.item.Title, Author: "worker"})
		require.NoError(t, err)
		p := f.store.(db.IssuePublicationStore)
		_, err = f.store.DisableIssueSyncBindingByID(ctx, f.binding.ID)
		require.NoError(t, err)
		claim := claimPublication(t, p, projectID, issue.ID, true)
		remote := publicationRemote()
		f.finishTask(f.at.Add(time.Second))
		remote.Status, remote.RawStatus, remote.Version = "closed", new("done"), *f.item.ClosedAt
		remote.SourceUpdatedAt, remote.SourceSnapshot = f.item.ClosedAt, db.SnapshotImport(f.batch, *f.item)
		_, _, err = p.AttachIssuePublication(ctx, db.IssuePublicationAttach{Guard: claim.Guard, Remote: remote, Actor: "worker"})
		require.NoError(t, err)
		require.NoError(t, p.ReleaseIssuePublication(ctx, claim.Guard))
		f.bind(twoWayConfig)
		f.sync()
		f.expect("open")
		f.switchBack()
		f.sync()
		f.expect("closed")
	})
	return nil
}

type oneWayTask struct {
	t       *testing.T
	store   db.Storage
	upsert  func(string) db.IssueSyncBinding
	binding db.IssueSyncBinding
	batch   db.ImportBatchParams
	item    *db.ImportItem
	at      time.Time
}

func newOneWayTask(t *testing.T, backend Backend) *oneWayTask {
	store := backend.Open(t)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	at := time.Now().UTC().Truncate(time.Millisecond).Add(-time.Hour)
	f := &oneWayTask{t: t, store: store, upsert: statusBindingFixture(t, store), at: at}
	b := f.bind(twoWayConfig)
	f.batch.ProjectID, f.batch.Source, f.batch.Actor = b.ProjectID, b.SourceKey, "notion-sync"
	f.batch.SourceOwnsContent = true
	f.batch.Items = []db.ImportItem{{ExternalID: publicationRemote().ExternalID, Title: "Task", Author: "worker", Status: "open", CreatedAt: at, UpdatedAt: at}}
	f.item = &f.batch.Items[0]
	return f
}

func (f *oneWayTask) bind(config string) db.IssueSyncBinding {
	f.binding = f.upsert(config)
	f.batch.ManageStatusSeparately = config == twoWayConfig
	return f.binding
}

func (f *oneWayTask) switchBack() {
	f.t.Helper()
	require.Nil(f.t, f.bind(oneWayConfig).LastCursorAt)
}

func (f *oneWayTask) start() {
	f.at = f.at.Add(time.Minute)
	b := f.binding
	_, ok, err := f.store.ClaimIssueSyncBinding(f.t.Context(), b.ID, b.Provider, f.at, f.at.Add(-time.Hour))
	require.NoError(f.t, err)
	require.True(f.t, ok)
	f.batch.IssueSyncGuard = &db.IssueSyncImportGuard{BindingID: b.ID, Provider: b.Provider, StartedAt: f.at}
}

func (f *oneWayTask) finish() {
	_, err := f.store.RecordIssueSyncSuccess(f.t.Context(), db.IssueSyncSuccessParams{BindingID: f.binding.ID, StartedAt: f.at, At: f.at, CursorAt: f.at})
	require.NoError(f.t, err)
}

func (f *oneWayTask) sync() []db.Event {
	f.start()
	_, events, err := f.store.ImportBatch(f.t.Context(), f.batch)
	require.NoError(f.t, err)
	f.finish()
	return events
}

func (f *oneWayTask) mapping() db.ImportMapping {
	m, err := f.store.ImportMappingBySource(f.t.Context(), f.batch.ProjectID, f.batch.Source, "issue", f.item.ExternalID)
	require.NoError(f.t, err)
	return m
}

func (f *oneWayTask) issue() db.Issue {
	issue, err := f.store.IssueByID(f.t.Context(), *f.mapping().IssueID)
	require.NoError(f.t, err)
	return issue
}

func (f *oneWayTask) expect(status string) db.Issue {
	f.t.Helper()
	issue := f.issue()
	require.Equal(f.t, status, issue.Status)
	require.Equal(f.t, f.item.Title, issue.Title)
	return issue
}

func (f *oneWayTask) finishTask(at time.Time) {
	f.item.ClosedReason = new("done")
	f.item.Status, f.item.UpdatedAt, f.item.ClosedAt = "closed", at, &at
}

func (f *oneWayTask) edit() {
	f.item.Title = "Edited task"
	f.finishTask(time.Now().UTC().Add(time.Minute))
}

func (f *oneWayTask) missClose() {
	f.sync()
	f.finishTask(f.at.Add(time.Second))
	f.sync()
	require.Empty(f.t, f.sync(), "unchanged two-way import")
	f.expect("open")
}

func (f *oneWayTask) closeLocally() {
	_, _, _, err := f.store.CloseIssue(f.t.Context(), f.issue().ID, "wontfix", "worker", "No longer needed", nil)
	require.NoError(f.t, err)
}

func (f *oneWayTask) reopen() {
	_, _, _, err := f.store.ReopenIssue(f.t.Context(), f.issue().ID, "worker")
	require.NoError(f.t, err)
}

func (f *oneWayTask) reopenBeforeTwoWay() {
	f.bind(oneWayConfig)
	f.sync()
	f.finishTask(f.at.Add(time.Second))
	f.sync()
	f.reopen()
	f.bind(twoWayConfig)
}
