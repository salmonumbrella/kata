package notionsync

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/issuesync"
)

type statusAdapterSession struct {
	*adapterSession
	writes  int
	page    string
	desired string
	readErr error
}

func (s *statusAdapterSession) ForRun(ctx context.Context) (Session, error) { return s, ctx.Err() }
func (s *statusAdapterSession) ReadStatus(_ context.Context, _ Config, pageID string) (issuesync.StatusObservation, error) {
	s.page = pageID
	if s.readErr != nil {
		return issuesync.StatusObservation{}, s.readErr
	}
	return issuesync.StatusObservation{RawStatus: new("complete-a"), Status: "closed", Version: time.Now().UTC()}, nil
}
func (s *statusAdapterSession) WriteStatus(ctx context.Context, c Config, pageID, desired string, admit func() error) (issuesync.StatusObservation, error) {
	if err := admit(); err != nil {
		return issuesync.StatusObservation{}, err
	}
	s.writes++
	s.desired = desired
	return s.ReadStatus(ctx, c, pageID)
}
func TestNotionStatusDeliveryUsesExistingPageIdentityBeforeContentFailure(t *testing.T) {
	store := adapterStore(t)
	c, err := ResolveConfig(groupSchema(), Selectors{StatusSync: "two-way"}, "")
	require.NoError(t, err)
	b := adapterBinding(t, store, c)
	p := pageFixture()
	at := time.Now().UTC().Truncate(time.Millisecond)
	_, _, err = store.ImportBatch(t.Context(), db.ImportBatchParams{ProjectID: b.ProjectID, Source: b.SourceKey, Actor: "notion-sync", Items: []db.ImportItem{{ExternalID: "page:" + p.Page.ID, Title: "Example task", Author: "worker", Status: "open", CreatedAt: at.Add(-time.Hour), UpdatedAt: at.Add(-time.Minute)}}})
	require.NoError(t, err)
	issue := importedIssue(t, store, b, p.Page.ID)
	_, _, _, err = store.CloseIssue(t.Context(), issue.ID, "done", "worker", "Completed task", nil)
	require.NoError(t, err)
	session := &statusAdapterSession{adapterSession: newAdapterSession(p)}
	session.source = groupSchema()
	session.onPages = func(context.Context, *time.Time) error { return errors.New("content list unavailable") }
	_, err = adapterRunner(store, session, &at).RunOnce(t.Context(), b.ID)
	require.ErrorContains(t, err, "content list unavailable")
	require.Equal(t, 1, session.writes)
	require.Equal(t, p.Page.ID, session.page)
	require.Equal(t, "closed", session.desired)
	for record, err := range store.ExportImportMappings(t.Context(), db.ExportFilter{}) {
		require.NoError(t, err)
		if record.ID > 0 && record.ExternalID == "page:"+p.Page.ID {
			require.Nil(t, record.PendingEventUID)
			require.Nil(t, record.RemoteLocator)
			require.NotNil(t, record.ObservedStatusAt)
		}
	}
}

func TestBlockedNotionPageStatusStillImportsContentAndAdvancesCursor(t *testing.T) {
	store := adapterStore(t)
	config, err := ResolveConfig(groupSchema(), Selectors{StatusSync: "two-way"}, "")
	require.NoError(t, err)
	binding := adapterBinding(t, store, config)
	at := time.Date(2026, 9, 29, 10, 0, 0, 0, time.UTC)
	oldPageID := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	_, _, err = store.ImportBatch(t.Context(), db.ImportBatchParams{ProjectID: binding.ProjectID, Source: binding.SourceKey, Actor: "notion-sync", Items: []db.ImportItem{{ExternalID: "page:" + oldPageID, Title: "Archived task", Author: "worker", Status: "open", CreatedAt: at.Add(-time.Hour), UpdatedAt: at.Add(-time.Minute)}}})
	require.NoError(t, err)

	page := pageFixture()
	page.Page.ID = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	page.Page.URL = "https://www.notion.so/" + page.Page.ID
	session := &statusAdapterSession{
		adapterSession: newAdapterSession(page),
		readErr:        blockedStatusPageError(errors.New("notion status page is unavailable or outside the selected data source")),
	}
	session.source = groupSchema()
	result, err := adapterRunner(store, session, &at).RunOnce(t.Context(), binding.ID)
	require.Error(t, err)
	require.True(t, issuesync.IsBlockedStatusWarning(err))
	require.Equal(t, 1, result.Import.Created)
	current, err := store.IssueSyncBindingByID(t.Context(), binding.ID)
	require.NoError(t, err)
	require.NotNil(t, current.LastCursorAt)
	require.Equal(t, at, *current.LastCursorAt)
}

type recurringSession struct {
	*adapterSession
	writes    []string
	snapshots [][]string
	at        *time.Time
}

func (s *recurringSession) ForRun(ctx context.Context) (Session, error) { return s, ctx.Err() }
func (s *recurringSession) Pages(ctx context.Context, _ Config, since *time.Time) ([]Page, error) {
	var pages []Page
	var ids []string
	for _, p := range s.pages {
		if since == nil || !p.UpdatedAt.Before(*since) {
			pages = append(pages, p)
			ids = append(ids, p.ID)
		}
	}
	s.snapshots = append(s.snapshots, ids)
	return pages, ctx.Err()
}
func (s *recurringSession) ReadStatus(_ context.Context, _ Config, id string) (issuesync.StatusObservation, error) {
	p := s.content[id]
	status := "open"
	if *p.Page.StatusID == "complete-a" {
		status = "closed"
	}
	return issuesync.StatusObservation{RawStatus: p.Page.StatusID, Status: status, Version: p.Page.UpdatedAt}, nil
}
func (s *recurringSession) WriteStatus(ctx context.Context, c Config, id, desired string, admit func() error) (issuesync.StatusObservation, error) {
	if desired != "closed" {
		return issuesync.StatusObservation{}, fmt.Errorf("unexpected desired status: %s", desired)
	}
	if err := admit(); err != nil {
		return issuesync.StatusObservation{}, err
	}
	s.writes = append(s.writes, id)
	p := s.content[id]
	p.Page.StatusID = new("complete-a")
	p.Page.UpdatedAt = *s.at
	s.content[id] = p
	for n := range s.pages {
		if s.pages[n].ID == id {
			s.pages[n] = p.Page
		}
	}
	return s.ReadStatus(ctx, c, id)
}

func TestRecurringInstancesRemainIndependent(t *testing.T) {
	for _, importBeforeClose := range []bool{false, true} {
		t.Run(fmt.Sprintf("import-before-close=%t", importBeforeClose), func(t *testing.T) {
			ctx := t.Context()
			store := adapterStore(t)
			c, err := ResolveConfig(groupSchema(), Selectors{StatusSync: "two-way"}, "")
			require.NoError(t, err)
			b := adapterBinding(t, store, c)
			first := pageFixture()
			first.Page.StatusID = new("ready")
			at := first.Page.UpdatedAt.Add(5 * time.Minute)
			session := &recurringSession{adapterSession: newAdapterSession(first), at: &at}
			session.source = groupSchema()
			runner := adapterRunner(store, session, &at)
			firstResult, err := runner.RunOnce(ctx, b.ID)
			require.NoError(t, err)
			require.Equal(t, 1, firstResult.Import.Created)
			old := importedIssue(t, store, b, first.Page.ID)
			if !importBeforeClose {
				_, _, _, err = store.CloseIssue(ctx, old.ID, "done", "worker", "Completed recurring task", nil)
				require.NoError(t, err)
			}
			next := first
			next.Page.ID = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
			next.Page.URL = "https://www.notion.so/" + next.Page.ID
			at = at.Add(5 * time.Minute)
			next.Page.CreatedAt = at.Add(-time.Minute)
			next.Page.UpdatedAt = next.Page.CreatedAt
			session.pages = append(session.pages, next.Page)
			session.content[next.Page.ID] = next
			result, err := runner.RunOnce(ctx, b.ID)
			require.NoError(t, err)
			require.Equal(t, 1, result.Import.Created)
			if importBeforeClose {
				require.Equal(t, []string{next.Page.ID}, session.snapshots[1])
			} else {
				require.Equal(t, []string{first.Page.ID, next.Page.ID}, session.snapshots[1])
			}
			newID := importedIssue(t, store, b, next.Page.ID).ID
			require.NotEqual(t, old.ID, newID)
			if importBeforeClose {
				_, _, _, err = store.CloseIssue(ctx, old.ID, "done", "worker", "Completed recurring task", nil)
				require.NoError(t, err)
			}
			for range 3 {
				at = at.Add(time.Minute)
				replay, err := runner.RunOnce(ctx, b.ID)
				require.NoError(t, err)
				require.Zero(t, replay.Import.Created)
			}
			require.Equal(t, []string{first.Page.ID, next.Page.ID}, session.snapshots[2])
			at = at.Add(5 * time.Minute)
			_, err = runner.RunOnce(ctx, b.ID)
			require.NoError(t, err)
			at = at.Add(time.Minute)
			_, err = runner.RunOnce(ctx, b.ID)
			require.NoError(t, err)
			require.Empty(t, session.snapshots[6])
			count := 0
			for record, err := range store.ExportImportMappings(ctx, db.ExportFilter{}) {
				require.NoError(t, err)
				if record.ID > 0 {
					count++
				}
			}
			require.Equal(t, 2, count)
			oldAgain := importedIssue(t, store, b, first.Page.ID)
			current := importedIssue(t, store, b, next.Page.ID)
			require.Equal(t, old.ID, oldAgain.ID)
			require.Equal(t, newID, current.ID)
			require.Equal(t, "closed", oldAgain.Status)
			require.Equal(t, "open", current.Status)
			require.Equal(t, []string{first.Page.ID}, session.writes)
			require.Equal(t, "complete-a", *session.content[first.Page.ID].Page.StatusID)
			require.Equal(t, "ready", *session.content[next.Page.ID].Page.StatusID)
		})
	}
}
