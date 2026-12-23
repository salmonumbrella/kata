package dbtest

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/uid"
)

func checkFederationResetAdvancesSnapshotCursor(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	for _, conditional := range []bool{false, true} {
		t.Run(fmt.Sprintf("conditional=%t", conditional), func(t *testing.T) {
			project, err := store.CreateProject(ctx, fmt.Sprintf("reset-replica-%t", conditional))
			require.NoError(t, err)
			_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Replica event", Author: "tester"})
			require.NoError(t, err)
			_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
			require.NoError(t, err)
			ui := store.(db.UIStore)
			before, err := ui.ReadUISnapshot(ctx, db.UISnapshotQuery{View: "all-open", ProjectUID: project.UID})
			require.NoError(t, err)
			require.Len(t, before.Issues, 1)
			if conditional {
				err = store.ResetFederatedProjectIfNoPendingPush(ctx, project.ID, 0, 0, store.InstanceUID(), before.Cursor)
			} else {
				err = store.ResetFederatedProject(ctx, project.ID, 0, 0)
			}
			require.NoError(t, err)
			after, err := ui.ReadUISnapshot(ctx, db.UISnapshotQuery{View: "all-open", ProjectUID: project.UID, ReuseAuthorityCursor: &before.Cursor})
			require.NoError(t, err)
			require.Greater(t, after.Cursor, before.Cursor)
			require.False(t, after.AuthorityReused)
			require.Empty(t, after.Issues)
		})
	}
	return nil
}

func checkReplyOnlyPurgeAdvancesSnapshotCursor(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()

	projectUID, err := uid.New()
	require.NoError(t, err)
	targetIssueUID, err := uid.New()
	require.NoError(t, err)
	targetCommentUID, err := uid.New()
	require.NoError(t, err)
	const importedAt = "2026-01-01T00:00:00.000Z"
	records := []db.ImportRecord{
		&db.ProjectExport{
			ID: 1, UID: projectUID, Name: "spoke-project", CreatedAt: importedAt,
			Metadata: []byte(`{}`), Revision: 1,
		},
		&db.IssueExport{
			ID: 1, UID: targetIssueUID, ProjectID: 1,
			ShortID: strings.ToLower(targetIssueUID[len(targetIssueUID)-4:]), Title: "Imported target",
			Status: "open", Author: "worker", CreatedAt: importedAt, UpdatedAt: importedAt,
			Metadata: []byte(`{}`), Revision: 1, ContentRevision: 1,
		},
		&db.CommentExport{
			ID: 1, UID: targetCommentUID, IssueID: 1, Author: "reviewer", Body: "Imported comment",
			CreatedAt: importedAt,
		},
	}
	require.NoError(t, store.ImportReplay(ctx, records, db.ImportOptions{MergeProject: true}))

	project, err := store.ProjectByUID(ctx, projectUID)
	require.NoError(t, err)
	target, err := store.IssueByUID(ctx, targetIssueUID, db.IncludeDeletedNo)
	require.NoError(t, err)
	source, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "Reply source", Author: "worker",
	})
	require.NoError(t, err)
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{
		IssueID: source.ID, Author: "worker", Body: "Reply to imported comment",
		ReplyToUID: targetCommentUID, ReplyKind: "reply",
	})
	require.NoError(t, err)

	uiStore, ok := store.(db.UIStore)
	require.True(t, ok, "storage backend must implement db.UIStore")
	before, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{View: "all-open"})
	require.NoError(t, err)
	require.Contains(t, uiIssueUIDs(before.Issues), targetIssueUID)

	log, err := store.PurgeIssue(ctx, target.ID, "worker", nil)
	require.NoError(t, err)
	require.Zero(t, log.EventCount, "the imported target has no events of its own")
	require.Nil(t, log.EventsDeletedMinID, "the surviving reply event is not deleted")
	require.Nil(t, log.EventsDeletedMaxID, "the surviving reply event is not deleted")

	afterCursor, err := uiStore.UIEventCursor(ctx)
	require.NoError(t, err)
	require.Greater(t, afterCursor, before.Cursor,
		"detaching a surviving reply target must invalidate snapshots even when purge deletes no events")

	after, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{
		View: "all-open", ReuseAuthorityCursor: &before.Cursor,
	})
	require.NoError(t, err)
	require.False(t, after.AuthorityReused, "purge must force the browser to rebuild stale collection authority")
	require.Greater(t, after.Cursor, before.Cursor)
	require.NotContains(t, uiIssueUIDs(after.Issues), targetIssueUID)
	return nil
}

func checkImportedCommentPurgeAdvancesSnapshotCursor(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()

	projectUID, err := uid.New()
	require.NoError(t, err)
	issueUID, err := uid.New()
	require.NoError(t, err)
	commentUID, err := uid.New()
	require.NoError(t, err)
	const importedAt = "2026-01-01T00:00:00.000Z"
	records := []db.ImportRecord{
		&db.ProjectExport{
			ID: 1, UID: projectUID, Name: "spoke-project", CreatedAt: importedAt,
			Metadata: []byte(`{}`), Revision: 1,
		},
		&db.IssueExport{
			ID: 1, UID: issueUID, ProjectID: 1, ShortID: strings.ToLower(issueUID[len(issueUID)-4:]),
			Title: "Imported issue", Status: "open", Author: "worker", CreatedAt: importedAt,
			UpdatedAt: importedAt, Metadata: []byte(`{}`), Revision: 1, ContentRevision: 1,
		},
		&db.CommentExport{
			ID: 1, UID: commentUID, IssueID: 1, Author: "reviewer", Body: "Imported comment",
			CreatedAt: importedAt,
		},
	}
	require.NoError(t, store.ImportReplay(ctx, records, db.ImportOptions{MergeProject: true}))

	project, err := store.ProjectByUID(ctx, projectUID)
	require.NoError(t, err)
	issue, err := store.IssueByUID(ctx, issueUID, db.IncludeDeletedNo)
	require.NoError(t, err)
	uiStore, ok := store.(db.UIStore)
	require.True(t, ok, "storage backend must implement db.UIStore")
	before, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{View: "all-open"})
	require.NoError(t, err)
	require.Contains(t, uiIssueUIDs(before.Issues), issueUID)

	log, err := store.PurgeIssue(ctx, issue.ID, "worker", nil)
	require.NoError(t, err)
	require.Equal(t, project.ID, log.ProjectID)
	require.Equal(t, int64(1), log.CommentCount)
	require.Zero(t, log.EventCount, "the imported issue has no events")
	require.Nil(t, log.EventsDeletedMinID)
	require.Nil(t, log.EventsDeletedMaxID)

	afterCursor, err := uiStore.UIEventCursor(ctx)
	require.NoError(t, err)
	require.Greater(t, afterCursor, before.Cursor,
		"purging imported comments must invalidate snapshots even when no events or replies exist")
	after, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{
		View: "all-open", ReuseAuthorityCursor: &before.Cursor,
	})
	require.NoError(t, err)
	require.False(t, after.AuthorityReused)
	require.Greater(t, after.Cursor, before.Cursor)
	require.NotContains(t, uiIssueUIDs(after.Issues), issueUID)
	return nil
}

func checkFederationHistory(t *testing.T, store db.Storage) error {
	checkMovedHistoryBackfill(t, store)
	ctx := t.Context()
	var ids []int64
	for _, name := range []string{"first", "second", "third", "fourth"} {
		p, err := store.CreateProject(ctx, name)
		require.NoError(t, err)
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "History", Author: "tester"})
		require.NoError(t, err)
		b, err := store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: p.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: p.ID, HubProjectUID: p.UID, Enabled: true, ReplayHorizonEventID: 10001, PullCursorEventID: 10001})
		require.NoError(t, err)
		require.NoError(t, store.RequestFederationHistory(ctx, p.ID))
		eventUID, err := uid.New()
		require.NoError(t, err)
		page := []db.HistoryEvent{{ID: 10000, ProjectUID: p.UID, EventUID: eventUID, OriginInstanceUID: store.InstanceUID(), ProjectName: name, IssueUID: &issue.UID, Type: "issue.created", Actor: "tester", Payload: []byte("{}"), CreatedAt: issue.CreatedAt}}
		page[0].ContentHash = remoteEventHash(t, page[0].RemoteEvent)
		stale := b
		stale.ReplayHorizonEventID++
		require.Error(t, store.SaveFederationHistory(ctx, stale, 0, 10000, page, ""))
		require.NoError(t, store.SaveFederationHistory(ctx, b, 0, 10000, page, ""))
		require.Error(t, store.SaveFederationHistory(ctx, b, 0, 10000, page, ""))
		require.NoError(t, store.RequestFederationHistory(ctx, p.ID))
		h, err := store.FederationHistory(ctx, p.ID)
		require.NoError(t, err)
		require.EqualValues(t, 10000, h.AfterID)
		q := db.EventsAfterParams{IssueUID: issue.UID, Backfilled: true, Limit: 10}
		rows, err := store.EventsAfter(ctx, q)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.EqualValues(t, 10000, rows[0].ID)
		ids = append(ids, p.ID)
		count, err := store.FederationHistoryCount(ctx, issue.UID)
		require.NoError(t, err)
		require.EqualValues(t, 1, count)
		window := db.EventsInWindowParams{ProjectID: p.ID, Since: "2000-01-01T00:00:00.000Z", Until: "3000-01-01T00:00:00.000Z"}
		live, err := store.EventsInWindow(ctx, window)
		require.NoError(t, err)
		window.IncludeHistory = true
		all, err := store.EventsInWindow(ctx, window)
		require.NoError(t, err)
		require.Len(t, all, len(live)+1)
		require.Equal(t, eventUID, all[0].UID)
		require.Equal(t, live, all[1:])
		ui, err := store.(db.UIStore).ReadUISnapshot(ctx, db.UISnapshotQuery{ProjectUID: p.UID, SelectedIssueUID: issue.UID, View: "all-open", IncludeHistory: true})
		require.NoError(t, err)
		require.Greater(t, len(ui.History), 1)
		require.Equal(t, eventUID, ui.History[len(ui.History)-1].UID)
		pending, err := store.PendingFederationPushEvents(ctx, p.ID, store.InstanceUID(), 0, 10)
		require.NoError(t, err)
		for _, event := range pending {
			require.NotEqual(t, eventUID, event.UID)
		}
		if name == "second" || name == "first" {
			other, err := store.CreateProject(ctx, name+"-origin")
			require.NoError(t, err)
			missing, err := uid.New()
			require.NoError(t, err)
			var extra []db.HistoryEvent
			for i, kind := range []string{"issue.commented", "issue.links_changed", "issue.edited"} {
				e := page[0]
				e.EventUID, err = uid.New()
				require.NoError(t, err)
				e.Type = kind
				e.IssueUID = &missing
				e.RelatedIssueUID = &issue.UID
				e.ProjectUID = other.UID
				if i == 1 {
					e.ProjectUID = missing
				}
				e.ContentHash = remoteEventHash(t, e.RemoteEvent)
				extra = append(extra, e)
			}
			extra = append(extra, db.HistoryEvent{ID: 10000, RemoteEvent: remoteEventFromStored(live[0])})
			require.NoError(t, store.SaveFederationHistory(ctx, b, 10000, 10000, extra, ""))
			duplicates, err := store.EventsAfter(ctx, q)
			require.NoError(t, err)
			require.Equal(t, rows, duplicates, "a live UID must hide its fetched copy")
			q.IssueUID = missing
			if name == "first" {
				fetched, err := store.EventsAfter(ctx, q)
				require.NoError(t, err)
				require.Len(t, fetched, 3)
				for _, e := range fetched {
					want := other.ID
					if e.Type == "issue.links_changed" {
						want = p.ID
					}
					require.Equal(t, want, e.ProjectID)
					require.Equal(t, remoteEventHash(t, remoteEventFromStored(e)), e.ContentHash)
				}
			}
		}
		if name == "first" {
			continue
		}
		_, err = store.LeaveFederationReplica(ctx, p.ID)
		require.NoError(t, err)
		if name == "third" {
			continue
		}
		if name == "fourth" {
			_, err = store.MergeProjects(ctx, db.MergeProjectsParams{SourceProjectID: p.ID, TargetProjectID: ids[2], Actor: "tester"})
			require.NoError(t, err)
			window.ProjectID = ids[2]
			merged, err := store.EventsInWindow(ctx, window)
			require.NoError(t, err)
			require.GreaterOrEqual(t, len(merged), 2)
			for _, row := range merged[:2] {
				require.EqualValues(t, 10000, row.ID)
				require.Equal(t, "third", row.ProjectName)
				require.Equal(t, remoteEventHash(t, remoteEventFromStored(row)), row.ContentHash)
			}
			continue
		}
		_, err = store.PurgeIssue(ctx, issue.ID, "tester", nil)
		require.NoError(t, err)
		rows, err = store.EventsAfter(ctx, q)
		require.NoError(t, err)
		require.Len(t, rows, 2)
		require.ElementsMatch(t, []string{"issue.commented", "issue.links_changed"}, []string{rows[0].Type, rows[1].Type})
	}
	require.Len(t, ids, 4)
	require.NoError(t, store.ResetFederatedProject(ctx, ids[0], 0, 0))
	h, err := store.FederationHistory(ctx, ids[0])
	require.NoError(t, err)
	require.Zero(t, h.AfterID)
	baseline, err := store.CreateProject(ctx, "baseline")
	require.NoError(t, err)
	_, err = store.EnableProjectFederation(ctx, baseline.ID, "tester")
	require.NoError(t, err)
	progress, err := store.FederationHistory(ctx, baseline.ID)
	require.NoError(t, err)
	require.Empty(t, progress.Starts)
	start, err := store.FederationHistoryStart(ctx, baseline.ID)
	require.NoError(t, err)
	require.NotEmpty(t, start)
	return nil
}

func checkMovedHistoryBackfill(t *testing.T, store db.Storage) {
	t.Helper()
	ctx := t.Context()
	source, err := store.CreateProject(ctx, "other-project")
	require.NoError(t, err)
	target, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: source.ID, Title: "Moved", Author: "worker"})
	require.NoError(t, err)
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "worker", Body: "Before move"})
	require.NoError(t, err)
	issue, err = store.IssueByID(ctx, issue.ID)
	require.NoError(t, err)
	_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: source.ID, ToProjectID: target.ID, IfMatchRev: issue.Revision, Actor: "worker"})
	require.NoError(t, err)
	binding, err := store.EnableProjectFederation(ctx, target.ID, "worker")
	require.NoError(t, err)

	beforeBaseline := func(history bool) []string {
		page, err := store.ReadFederation(ctx, db.FederationReadParams{ProjectID: target.ID, Limit: 100, Features: db.SupportedEventFeatures, History: history})
		require.NoError(t, err)
		var types []string
		for _, event := range page.Events {
			if event.ID < binding.ReplayHorizonEventID && db.EventIssueUID(event.IssueUID) == issue.UID {
				types = append(types, event.Type)
			}
		}
		return types
	}
	require.Empty(t, beforeBaseline(false))
	require.Equal(t, []string{"issue.created", "issue.commented", "issue.moved"}, beforeBaseline(true))
}
