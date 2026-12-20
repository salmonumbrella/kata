package dbtest

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func checkStatusLinkClosureTimestamps(t *testing.T, s db.Storage) error {
	for _, early := range []bool{true, false} {
		t.Run(fmt.Sprintf("early-%v", early), func(t *testing.T) {
			ctx := t.Context()
			f, err := createIssueFixture(ctx, s, fmt.Sprintf("closure-%v", early), "Native title", "worker", nil)
			require.NoError(t, err)
			body := "Native body"
			edited, err := s.EditIssueAtomic(ctx, db.EditIssueAtomicParams{IssueID: f.Issue.ID, Actor: "worker", Body: &body})
			require.NoError(t, err)
			b, err := s.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: f.Project.ID, Provider: "github", SourceKey: fmt.Sprintf("github:closure-%v", early), RemoteID: "example", DisplayName: "Example", Config: []byte(`{"status_sync":"one-way"}`), IntervalSeconds: 60})
			require.NoError(t, err)
			remoteAt := f.Issue.CreatedAt.Add(-time.Hour)
			remote := db.IssuePublicationRemote{ExternalID: "remote", Status: "open", RawStatus: new("open"), Version: remoteAt, SourceUpdatedAt: &remoteAt}
			_, _, err = s.ChangeIssueStatusLink(ctx, db.IssueStatusLink{Binding: b, Issue: edited.Issue, Actor: "worker", Remote: &remote})
			require.NoError(t, err)
			_, _, _, err = s.CloseIssue(ctx, f.Issue.ID, "done", "worker", "Completed locally", nil)
			require.NoError(t, err)
			_, _, _, err = s.ReopenIssue(ctx, f.Issue.ID, "worker")
			require.NoError(t, err)
			before, err := s.IssueByID(ctx, f.Issue.ID)
			require.NoError(t, err)
			closedAt := f.Issue.CreatedAt.Add(time.Minute)
			if early {
				closedAt = remoteAt.Add(time.Minute)
			}
			batch := db.ImportBatchParams{ProjectID: f.Project.ID, Source: b.SourceKey, Actor: "sync", Items: []db.ImportItem{{ExternalID: remote.ExternalID, Title: "Remote title", Body: "Remote body", Author: "remote", Status: "closed", ClosedReason: new("done"), CreatedAt: remoteAt, UpdatedAt: closedAt.Add(time.Minute), ClosedAt: &closedAt}}}
			_, _, err = s.ImportBatch(ctx, batch)
			require.NoError(t, err)
			current, err := s.IssueByID(ctx, f.Issue.ID)
			require.NoError(t, err)
			expected := closedAt
			if early {
				expected = before.CreatedAt
			}
			require.Equal(t, "closed", current.Status)
			require.NotNil(t, current.ClosedAt)
			require.True(t, expected.Equal(*current.ClosedAt), "closed_at = %s, want %s", current.ClosedAt, expected)
			require.Equal(t, edited.Issue.Title, current.Title)
			require.Equal(t, body, current.Body)
			require.True(t, before.CreatedAt.Equal(current.CreatedAt))
			require.True(t, before.UpdatedAt.Equal(current.UpdatedAt))
			result, events, err := s.ImportBatch(ctx, batch)
			require.NoError(t, err)
			require.Equal(t, 1, result.Unchanged)
			require.Empty(t, events)
			replayed, err := s.IssueByID(ctx, f.Issue.ID)
			require.NoError(t, err)
			require.Equal(t, current.Revision, replayed.Revision)
		})
	}
	return nil
}

func checkStatusLinks(t *testing.T, s db.Storage, backend Backend) error {
	t.Run("two-way observation reconciles after direction change", func(t *testing.T) {
		ctx := t.Context()
		f, err := createIssueFixture(ctx, s, "linked-direction-project", "Native", "worker", nil)
		require.NoError(t, err)
		params := db.UpsertIssueSyncBindingParams{ProjectID: f.Project.ID, Provider: "github", SourceKey: "github:linked-direction", RemoteID: "example", DisplayName: "Example", Config: []byte(`{"status_sync":"one-way"}`), IntervalSeconds: 60}
		b, err := s.UpsertIssueSyncBinding(ctx, params)
		require.NoError(t, err)
		at := f.Issue.CreatedAt.Add(time.Minute)
		remote := db.IssuePublicationRemote{ExternalID: "linked", Status: "open", RawStatus: new("open"), Version: at}
		mapping, _, err := s.ChangeIssueStatusLink(ctx, db.IssueStatusLink{Binding: b, Issue: f.Issue, Actor: "worker", Remote: &remote})
		require.NoError(t, err)
		_, _, _, err = s.CloseIssue(ctx, f.Issue.ID, "done", "worker", "Completed locally", nil)
		require.NoError(t, err)
		params.Config = []byte(`{"status_sync":"two-way"}`)
		b, err = s.UpsertIssueSyncBinding(ctx, params)
		require.NoError(t, err)
		_, claimed, err := s.ClaimIssueSyncBinding(ctx, b.ID, b.Provider, at, at.Add(-time.Hour))
		require.NoError(t, err)
		require.True(t, claimed)
		guard := db.IssueSyncImportGuard{BindingID: b.ID, Provider: b.Provider, StartedAt: at}
		changed, _, err := s.(db.IssueStatusWriter).ObserveIssueStatus(ctx, db.IssueStatusObservationParams{Guard: guard, MappingID: mapping.ID, ExternalID: mapping.ExternalID, IssueUID: f.Issue.UID, Observation: db.IssueStatusObservation{Raw: new("open"), Version: at.Add(time.Minute)}, Status: "open"})
		require.NoError(t, err)
		require.True(t, changed)
		current, err := s.IssueByID(ctx, f.Issue.ID)
		require.NoError(t, err)
		require.Equal(t, "open", current.Status)
	})
	t.Run("direct import preserves local edits on repeated upstream status", func(t *testing.T) {
		ctx := t.Context()
		f, err := createIssueFixture(ctx, s, "linked-direct-project", "Native", "worker", nil)
		require.NoError(t, err)
		b, err := s.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: f.Project.ID, Provider: "github", SourceKey: "github:linked-direct", RemoteID: "example", DisplayName: "Example", Config: []byte(`{"status_sync":"one-way"}`), IntervalSeconds: 60})
		require.NoError(t, err)
		version := f.Issue.CreatedAt.Add(time.Minute)
		remote := db.IssuePublicationRemote{ExternalID: "linked", Status: "open", RawStatus: new("open"), Version: version, SourceUpdatedAt: &version}
		_, _, err = s.ChangeIssueStatusLink(ctx, db.IssueStatusLink{Binding: b, Issue: f.Issue, Actor: "worker", Remote: &remote})
		require.NoError(t, err)
		_, _, _, err = s.CloseIssue(ctx, f.Issue.ID, "done", "worker", "Completed locally", nil)
		require.NoError(t, err)
		item := db.ImportItem{ExternalID: remote.ExternalID, Title: "Remote", Author: "remote", Status: "open", CreatedAt: f.Issue.CreatedAt, UpdatedAt: version.Add(time.Minute)}
		batch := db.ImportBatchParams{ProjectID: f.Project.ID, Source: b.SourceKey, Actor: "sync", Items: []db.ImportItem{item}}
		_, events, err := s.ImportBatch(ctx, batch)
		require.NoError(t, err)
		require.Empty(t, events)
		current, err := s.IssueByID(ctx, f.Issue.ID)
		require.NoError(t, err)
		require.Equal(t, "closed", current.Status)
		require.Equal(t, "Native", current.Title)
	})
	t.Run("one-way links settle and preserve paused delivery", func(t *testing.T) {
		ctx := t.Context()
		f, err := createIssueFixture(ctx, s, "linked-fanout-project", "Native", "worker", nil)
		require.NoError(t, err)
		type target struct {
			binding db.IssueSyncBinding
			mapping db.ImportMapping
		}
		bind := func(provider, mode string) target {
			remoteID := "example"
			if provider == "linear" {
				remoteID = "00000000-0000-0000-0000-000000000001/00000000-0000-0000-0000-000000000002"
			}
			b, err := s.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: f.Project.ID, Provider: provider, SourceKey: provider + ":" + remoteID, RemoteID: remoteID, DisplayName: "Example", AddSource: true, Config: []byte(`{"status_sync":"` + mode + `"}`), IntervalSeconds: 60})
			require.NoError(t, err)
			remote := db.IssuePublicationRemote{ExternalID: provider + "-item", Status: "open", RawStatus: new("open"), Version: f.Issue.CreatedAt}
			if provider == "linear" {
				remote.Version = time.Time{}
			}
			m, _, err := s.ChangeIssueStatusLink(ctx, db.IssueStatusLink{Binding: b, Issue: f.Issue, Actor: "worker", Remote: &remote})
			require.NoError(t, err)
			return target{binding: b, mapping: m}
		}
		first, second, paused := bind("notion", "one-way"), bind("linear", "one-way"), bind("github", "two-way")
		_, err = s.DisableIssueSyncBindingByID(ctx, paused.binding.ID)
		require.NoError(t, err)
		at := f.Issue.CreatedAt.Add(time.Minute)
		claim := func(tg target) db.IssueSyncImportGuard {
			_, ok, err := s.ClaimIssueSyncBinding(ctx, tg.binding.ID, tg.binding.Provider, at, at.Add(-time.Hour))
			require.NoError(t, err)
			require.True(t, ok)
			return db.IssueSyncImportGuard{BindingID: tg.binding.ID, Provider: tg.binding.Provider, StartedAt: at}
		}
		firstGuard, secondGuard := claim(first), claim(second)
		observe := func(tg target, guard db.IssueSyncImportGuard, status string, version time.Time) []db.Event {
			_, events, err := s.(db.IssueStatusWriter).ObserveIssueStatus(ctx, db.IssueStatusObservationParams{Guard: guard, MappingID: tg.mapping.ID, ExternalID: tg.mapping.ExternalID, IssueUID: f.Issue.UID, Observation: db.IssueStatusObservation{Raw: &status, Version: version}, Status: status})
			require.NoError(t, err)
			return events
		}
		events := observe(first, firstGuard, "closed", at)
		require.Len(t, events, 1)
		query := s.(interface {
			QueryRowContext(context.Context, string, ...any) *sql.Row
		})
		pending := func() string {
			var uid *string
			require.NoError(t, query.QueryRowContext(ctx, `SELECT pending_event_uid FROM import_mappings WHERE id=$1`, paused.mapping.ID).Scan(&uid))
			if uid == nil {
				return ""
			}
			return *uid
		}
		require.Equal(t, events[0].UID, pending())
		for n := range 3 {
			require.Empty(t, observe(second, secondGuard, "open", at.Add(time.Duration(n+1)*time.Minute)))
			require.Empty(t, observe(first, firstGuard, "closed", at.Add(time.Duration(n+1)*time.Minute)))
			require.Equal(t, events[0].UID, pending())
		}
		issue, err := s.IssueByID(ctx, f.Issue.ID)
		require.NoError(t, err)
		require.Equal(t, "closed", issue.Status)
	})
	t.Run("link rejects a mapped legacy alias", func(t *testing.T) {
		ctx := t.Context()
		f, err := createIssueFixture(ctx, s, "linked-alias-project", "Owner", "worker", nil)
		require.NoError(t, err)
		b, err := s.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: f.Project.ID, Provider: "github", SourceKey: "github:linked-alias", RemoteID: "example", DisplayName: "Example", Config: []byte(`{}`), IntervalSeconds: 60})
		require.NoError(t, err)
		_, err = s.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: f.Project.ID, Source: b.SourceKey, ExternalID: "old-id", ObjectType: "issue", IssueID: &f.Issue.ID})
		require.NoError(t, err)
		candidate, _, err := s.CreateIssue(ctx, db.CreateIssueParams{ProjectID: f.Project.ID, Title: "Candidate", Author: "worker"})
		require.NoError(t, err)
		remote := db.IssuePublicationRemote{ExternalID: "new-id", LegacyExternalIDs: []string{"old-id"}, Status: "open"}
		_, _, err = s.ChangeIssueStatusLink(ctx, db.IssueStatusLink{Binding: b, Issue: candidate, Actor: "worker", Remote: &remote})
		require.ErrorIs(t, err, db.ErrIssueStatusConflict)
	})
	t.Run("mapping writes preserve sync ownership", func(t *testing.T) {
		ctx := t.Context()
		f, err := createIssueFixture(ctx, s, "mapping-ownership-project", "Native issue", "worker", nil)
		require.NoError(t, err)
		linkBinding, err := s.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: f.Project.ID, Provider: "github", SourceKey: "github:mapping-ownership", RemoteID: "example", DisplayName: "Example", Config: []byte(`{}`), IntervalSeconds: 60})
		require.NoError(t, err)
		ownerBinding, err := s.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: f.Project.ID, Provider: "notion", SourceKey: "notion:mapping-ownership", RemoteID: "example", DisplayName: "Example", Config: []byte(`{}`), IntervalSeconds: 60})
		require.NoError(t, err)
		remote := db.IssuePublicationRemote{ExternalID: "linked", Status: "open"}
		_, _, err = s.ChangeIssueStatusLink(ctx, db.IssueStatusLink{Binding: linkBinding, Issue: f.Issue, Actor: "worker", Remote: &remote})
		require.NoError(t, err)
		_, err = s.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: f.Project.ID, Source: ownerBinding.SourceKey, ExternalID: "owner", ObjectType: "issue", IssueID: &f.Issue.ID})
		require.NoError(t, err)
		_, err = s.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: f.Project.ID, Source: linkBinding.SourceKey, ExternalID: "duplicate", ObjectType: "issue", IssueID: &f.Issue.ID})
		require.Error(t, err, "one source cannot map the same issue twice")
		other, _, err := s.CreateIssue(ctx, db.CreateIssueParams{ProjectID: f.Project.ID, Title: "Other", Author: "worker"})
		require.NoError(t, err)
		_, err = s.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: f.Project.ID, Source: linkBinding.SourceKey, ExternalID: remote.ExternalID, ObjectType: "issue", IssueID: &other.ID})
		require.Error(t, err, "a status-only link cannot be retargeted through content mapping")
		kept, err := s.ImportMappingBySource(ctx, f.Project.ID, linkBinding.SourceKey, "issue", remote.ExternalID)
		require.NoError(t, err)
		require.True(t, kept.StatusOnly)
		require.Equal(t, f.Issue.ID, *kept.IssueID)
	})
	t.Run("same pair content mapping remains an import", func(t *testing.T) {
		ctx := t.Context()
		project, err := s.CreateProject(ctx, "same-pair-content-owner")
		require.NoError(t, err)
		binding, err := s.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: project.ID, Provider: "github", SourceKey: "github:same-pair", RemoteID: "example", DisplayName: "Example", Config: []byte(`{}`), IntervalSeconds: 60})
		require.NoError(t, err)
		at := time.Now().UTC().Add(-time.Hour)
		batch := db.ImportBatchParams{ProjectID: project.ID, Source: binding.SourceKey, Actor: "sync", Items: []db.ImportItem{{ExternalID: "task", Title: "Original", Author: "remote", Status: "open", CreatedAt: at, UpdatedAt: at}}}
		_, _, err = s.ImportBatch(ctx, batch)
		require.NoError(t, err)
		mapping, err := s.ImportMappingBySource(ctx, project.ID, binding.SourceKey, "issue", "task")
		require.NoError(t, err)
		issue, err := s.IssueByID(ctx, *mapping.IssueID)
		require.NoError(t, err)
		remote := db.IssuePublicationRemote{ExternalID: "task", Status: "open"}
		_, _, err = s.ChangeIssueStatusLink(ctx, db.IssueStatusLink{Binding: binding, Issue: issue, Actor: "worker", Remote: &remote})
		require.ErrorIs(t, err, db.ErrIssueStatusConflict)
		batch.Items[0].Title = "Updated upstream"
		batch.Items[0].UpdatedAt = at.Add(time.Minute)
		_, _, err = s.ImportBatch(ctx, batch)
		require.NoError(t, err)
		mapping, err = s.ImportMappingBySource(ctx, project.ID, binding.SourceKey, "issue", "task")
		require.NoError(t, err)
		require.False(t, mapping.StatusOnly)
		updated, err := s.IssueByID(ctx, issue.ID)
		require.NoError(t, err)
		require.Equal(t, "Updated upstream", updated.Title)
	})
	t.Run("imported edges do not touch linked targets", func(t *testing.T) {
		ctx := t.Context()
		f, err := createIssueFixture(ctx, s, "linked-edge-project", "Native parent", "worker", nil)
		require.NoError(t, err)
		b, err := s.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: f.Project.ID, Provider: "github", SourceKey: "github:linked-edge", RemoteID: "example", DisplayName: "Example", Config: []byte(`{}`), IntervalSeconds: 60})
		require.NoError(t, err)
		remote := db.IssuePublicationRemote{ExternalID: "parent", Status: "open"}
		_, _, err = s.ChangeIssueStatusLink(ctx, db.IssueStatusLink{Binding: b, Issue: f.Issue, Actor: "worker", Remote: &remote})
		require.NoError(t, err)
		at := f.Issue.CreatedAt.Add(time.Minute)
		batch := db.ImportBatchParams{ProjectID: f.Project.ID, Source: b.SourceKey, Actor: "sync", Items: []db.ImportItem{
			{ExternalID: "parent", Title: "Remote parent", Author: "remote", Status: "open", CreatedAt: at, UpdatedAt: at},
			{ExternalID: "child", Title: "Remote child", Author: "remote", Status: "open", CreatedAt: at, UpdatedAt: at, Links: []db.ImportLink{{Type: "parent", TargetExternalID: "parent"}}},
		}}
		_, _, err = s.ImportBatch(ctx, batch)
		require.NoError(t, err)
		links, err := s.LinksByIssue(ctx, f.Issue.ID)
		require.NoError(t, err)
		require.Empty(t, links, "the source cannot import relationships onto its status-only link")
		batch.Items = []db.ImportItem{
			{ExternalID: "other", Title: "Other", Author: "remote", Status: "open", CreatedAt: at, UpdatedAt: at.Add(time.Minute)},
			{ExternalID: "child", Title: "Remote child", Author: "remote", Status: "open", CreatedAt: at, UpdatedAt: at.Add(time.Minute), Links: []db.ImportLink{{Type: "related", TargetExternalID: "parent"}, {Type: "related", TargetExternalID: "other"}}},
		}
		_, _, err = s.ImportBatch(ctx, batch)
		require.NoError(t, err)
		links, err = s.LinksByIssue(ctx, f.Issue.ID)
		require.NoError(t, err)
		require.Empty(t, links, "a stored linked target remains protected when omitted from the batch")
		child, err := s.ImportMappingBySource(ctx, f.Project.ID, b.SourceKey, "issue", "child")
		require.NoError(t, err)
		links, err = s.LinksByIssue(ctx, *child.IssueID)
		require.NoError(t, err)
		require.Len(t, links, 1, "unrelated imported edges remain allowed")
		batch.Items[1].Links = nil
		batch.Items[1].UpdatedAt = at.Add(2 * time.Minute)
		_, _, err = s.ImportBatch(ctx, batch)
		require.NoError(t, err)
		links, err = s.LinksByIssue(ctx, *child.IssueID)
		require.NoError(t, err)
		require.Empty(t, links, "omitting an ordinary imported edge removes it")
	})
	statusLinkRegressions(t, s, backend)
	ctx := t.Context()
	f, err := createIssueFixture(ctx, s, "example-project", "Native title", "worker", nil)
	require.NoError(t, err)
	body := "Native body"
	edited, err := s.EditIssueAtomic(ctx, db.EditIssueAtomicParams{IssueID: f.Issue.ID, Actor: "worker", Body: &body})
	require.NoError(t, err)
	f.Issue = edited.Issue
	b, err := s.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: f.Project.ID, Provider: "github", SourceKey: "github:example", RemoteID: "example", DisplayName: "Example", Config: []byte(`{"status_sync":"two-way"}`), IntervalSeconds: 60})
	require.NoError(t, err)
	at := f.Issue.CreatedAt.Add(-5 * time.Minute)
	remote := db.IssuePublicationRemote{ExternalID: "remote", Status: "open", RawStatus: new("open"), Version: at, Locator: "42"}
	in := db.IssueStatusLink{Binding: b, Issue: f.Issue, Actor: "worker", Remote: &remote}
	m, events, err := s.ChangeIssueStatusLink(ctx, in)
	require.NoError(t, err)
	require.True(t, m.StatusOnly)
	require.Nil(t, m.SourceUpdatedAt, "observation time is not a provider content clock")
	require.Len(t, events, 1)
	require.Equal(t, "worker", events[0].Actor)
	same, events, err := s.ChangeIssueStatusLink(ctx, in)
	require.NoError(t, err)
	require.Equal(t, m.ID, same.ID)
	require.Empty(t, events)
	// A status-only link under another source does not own publication content.
	contentBinding, err := s.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: f.Project.ID, Provider: "notion", SourceKey: "notion:example", RemoteID: "example", DisplayName: "Example", Config: []byte(`{}`), IntervalSeconds: 60})
	require.NoError(t, err)
	_, err = s.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: f.Project.ID, Source: contentBinding.SourceKey, ExternalID: "page:example", ObjectType: "issue", IssueID: &f.Issue.ID})
	require.NoError(t, err)
	now := time.Now().UTC()
	pub := s.(db.IssuePublicationStore)
	again, err := pub.ClaimIssuePublication(ctx, db.IssuePublicationClaimParams{ProjectID: f.Project.ID, IssueID: f.Issue.ID, Provider: "notion", Now: now, StaleBefore: now.Add(-time.Hour)})
	require.NoError(t, err)
	require.NotNil(t, again.Mapping)
	_, err = pub.ClaimIssuePublication(ctx, db.IssuePublicationClaimParams{ProjectID: f.Project.ID, IssueID: f.Issue.ID, Provider: "github", Now: now, StaleBefore: now.Add(-time.Hour)})
	require.ErrorIs(t, err, db.ErrImportValidation)
	contentOwned, _, err := s.CreateIssue(ctx, db.CreateIssueParams{ProjectID: f.Project.ID, Title: "Content owned", Author: "worker"})
	require.NoError(t, err)
	_, err = s.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: f.Project.ID, Source: contentBinding.SourceKey, ExternalID: "page:other", ObjectType: "issue", IssueID: &contentOwned.ID})
	require.NoError(t, err)
	_, err = pub.ClaimIssuePublication(ctx, db.IssuePublicationClaimParams{ProjectID: f.Project.ID, IssueID: contentOwned.ID, Provider: "github", Now: now, StaleBefore: now.Add(-time.Hour)})
	require.ErrorIs(t, err, db.ErrImportValidation)
	claimAt := time.Now().UTC().Truncate(time.Millisecond)
	_, claimed, err := s.ClaimIssueSyncBinding(ctx, b.ID, b.Provider, claimAt, claimAt.Add(-time.Hour))
	require.NoError(t, err)
	require.True(t, claimed)
	_, events, err = s.ChangeIssueStatusLink(ctx, in)
	require.NoError(t, err)
	require.Empty(t, events)
	unlink := in
	unlink.Remote = nil
	_, _, err = s.ChangeIssueStatusLink(ctx, unlink)
	require.ErrorIs(t, err, db.ErrIssueSyncAlreadyRunning)
	_, err = s.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	}).ExecContext(ctx, `UPDATE issue_sync_status SET sync_started_at=NULL WHERE binding_id=$1`, b.ID)
	require.NoError(t, err)
	other, _, err := s.CreateIssue(ctx, db.CreateIssueParams{ProjectID: b.ProjectID, Title: "Other", Author: "worker"})
	require.NoError(t, err)
	publication := s.(db.IssuePublicationStore)
	claim, err := publication.ClaimIssuePublication(ctx, db.IssuePublicationClaimParams{ProjectID: b.ProjectID, IssueID: other.ID, Provider: b.Provider, Now: claimAt, StaleBefore: claimAt.Add(-time.Hour)})
	require.NoError(t, err)
	pending, err := publication.BeginIssuePublication(ctx, claim.Guard, publicationAttempt)
	require.NoError(t, err)
	created := db.IssuePublicationRemote{ExternalID: "pending-remote", Status: "open"}
	require.NoError(t, publication.RecordIssuePublicationCreated(ctx, claim.Guard, pending.AttemptUID, created))
	third, _, err := s.CreateIssue(ctx, db.CreateIssueParams{ProjectID: b.ProjectID, Title: "Third", Author: "worker"})
	require.NoError(t, err)
	candidate := in
	candidate.Issue = third
	candidate.Remote = &db.IssuePublicationRemote{ExternalID: "unrelated", Status: "open"}
	_, _, err = s.ChangeIssueStatusLink(ctx, candidate)
	require.NoError(t, err, "an unrelated pending publication must not block linking")
	candidate.Issue = other
	candidate.Remote = &db.IssuePublicationRemote{ExternalID: "unclaimed", Status: "open"}
	_, _, err = s.ChangeIssueStatusLink(ctx, candidate)
	require.Error(t, err, "the pending publication's issue conflicts")
	candidate.Issue = third
	candidate.Remote = &created
	// Use a fresh issue so its existing mapping does not mask the recovery guard.
	fourth, _, err := s.CreateIssue(ctx, db.CreateIssueParams{ProjectID: b.ProjectID, Title: "Fourth", Author: "worker"})
	require.NoError(t, err)
	candidate.Issue = fourth
	_, _, err = s.ChangeIssueStatusLink(ctx, candidate)
	require.Error(t, err, "the pending publication's remote conflicts")
	require.NoError(t, publication.ReleaseIssuePublication(ctx, claim.Guard))
	_, err = s.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	}).ExecContext(ctx, `DELETE FROM meta WHERE key=$1`, db.IssuePublicationMetaPrefix+f.Issue.ProjectUID)
	require.NoError(t, err)
	conflict := in
	conflict.Issue = other
	_, _, err = s.ChangeIssueStatusLink(ctx, conflict)
	require.ErrorIs(t, err, db.ErrIssueStatusConflict)
	conflict = in
	conflict.Remote = &db.IssuePublicationRemote{ExternalID: "different", Status: "open"}
	_, _, err = s.ChangeIssueStatusLink(ctx, conflict)
	require.ErrorIs(t, err, db.ErrIssueStatusConflict)
	batch := db.ImportBatchParams{ProjectID: b.ProjectID, Source: b.SourceKey, Actor: "github-sync", Items: []db.ImportItem{{ExternalID: "remote", Title: "Upstream", Body: "Remote content", Status: "open", Author: "external", CreatedAt: at, UpdatedAt: at.Add(time.Minute), Labels: []string{"remote"}, Comments: []db.ImportComment{{ExternalID: "note", Body: "Note", Author: "external", CreatedAt: at}}}}}
	result, events, err := s.ImportBatch(ctx, batch)
	require.NoError(t, err)
	require.Equal(t, 1, result.Unchanged)
	require.Empty(t, events)
	current, err := s.IssueByID(ctx, f.Issue.ID)
	require.NoError(t, err)
	require.Equal(t, f.Issue.Title, current.Title)
	require.Equal(t, f.Issue.Body, current.Body)
	// An unchanged remote version cannot undo a later local close.
	_, _, _, err = s.CloseIssue(ctx, f.Issue.ID, "done", "worker", "Completed locally", nil)
	require.NoError(t, err)
	_, _, err = s.ImportBatch(ctx, batch)
	require.NoError(t, err)
	current, err = s.IssueByID(ctx, f.Issue.ID)
	require.NoError(t, err)
	require.Equal(t, "closed", current.Status)
	_, reopen, _, err := s.ReopenIssue(ctx, f.Issue.ID, "worker")
	require.NoError(t, err)
	batch.Items[0].UpdatedAt = at.Add(90 * time.Second)
	_, _, err = s.ImportBatch(ctx, batch)
	require.NoError(t, err)
	var pendingUID *string
	query := s.(interface {
		QueryRowContext(context.Context, string, ...any) *sql.Row
	})
	require.NoError(t, query.QueryRowContext(ctx, `SELECT pending_event_uid FROM import_mappings WHERE id=$1`, m.ID).Scan(&pendingUID))
	require.Equal(t, &reopen.UID, pendingUID)
	// A local comment after the remote update does not suppress the newer remote status.
	_, _, err = s.CreateComment(ctx, db.CreateCommentParams{IssueID: f.Issue.ID, Author: "worker", Body: "Local comment"})
	require.NoError(t, err)
	commented, err := s.IssueByID(ctx, f.Issue.ID)
	require.NoError(t, err)
	// A newer upstream close changes only status, and older replay must not undo it.
	closedAt := at.Add(2 * time.Minute)
	batch.Items[0].Status = "closed"
	batch.Items[0].ClosedReason = new("done")
	batch.Items[0].ClosedAt = &closedAt
	batch.Items[0].UpdatedAt = closedAt
	result, _, err = s.ImportBatch(ctx, batch)
	require.NoError(t, err)
	require.Equal(t, 1, result.Updated)
	current, err = s.IssueByID(ctx, f.Issue.ID)
	require.NoError(t, err)
	require.Equal(t, "closed", current.Status)
	require.NoError(t, query.QueryRowContext(ctx, `SELECT pending_event_uid FROM import_mappings WHERE id=$1`, m.ID).Scan(&pendingUID))
	require.Nil(t, pendingUID, "upstream transition supersedes stale reopen")
	var effective *string
	require.NoError(t, query.QueryRowContext(ctx, `SELECT observed_effective_status FROM import_mappings WHERE id=$1`, m.ID).Scan(&effective))
	require.Equal(t, new("closed"), effective)
	require.Equal(t, f.Issue.Title, current.Title)
	require.Equal(t, f.Issue.Body, current.Body)
	require.True(t, commented.UpdatedAt.Equal(current.UpdatedAt))
	// An equal-state newer version also fences an older opposite-state replay.
	batch.Items[0].UpdatedAt = closedAt.Add(time.Minute)
	_, _, err = s.ImportBatch(ctx, batch)
	require.NoError(t, err)
	batch.Items[0].Status = "open"
	batch.Items[0].ClosedReason = nil
	batch.Items[0].ClosedAt = nil
	batch.Items[0].UpdatedAt = closedAt.Add(30 * time.Second)
	_, _, err = s.ImportBatch(ctx, batch)
	require.NoError(t, err)
	current, err = s.IssueByID(ctx, f.Issue.ID)
	require.NoError(t, err)
	require.Equal(t, "closed", current.Status)
	readAt := time.Now().UTC().Add(time.Hour).Truncate(time.Millisecond)
	_, claimed, err = s.ClaimIssueSyncBinding(ctx, b.ID, b.Provider, readAt, readAt.Add(-time.Hour))
	require.NoError(t, err)
	require.True(t, claimed)
	guard := db.IssueSyncImportGuard{BindingID: b.ID, Provider: b.Provider, StartedAt: readAt}
	observation := db.IssueStatusObservationParams{Guard: guard, MappingID: m.ID, ExternalID: m.ExternalID, IssueUID: f.Issue.UID, Observation: db.IssueStatusObservation{Raw: new("closed"), Version: readAt}, Status: "closed"}
	changed, _, err := s.ObserveIssueStatus(ctx, observation)
	require.NoError(t, err)
	require.False(t, changed)
	_, fresh, _, err := s.ReopenIssue(ctx, f.Issue.ID, "worker")
	require.NoError(t, err)
	observation.Observation = db.IssueStatusObservation{Raw: new("open"), Version: readAt.Add(time.Minute)}
	observation.Status, observation.ServicedEventUID = "open", reopen.UID
	_, _, err = s.ObserveIssueStatus(ctx, observation)
	require.NoError(t, err)
	require.NoError(t, query.QueryRowContext(ctx, `SELECT pending_event_uid FROM import_mappings WHERE id=$1`, m.ID).Scan(&pendingUID))
	require.Equal(t, &fresh.UID, pendingUID)
	observation.ServicedEventUID = fresh.UID
	_, _, err = s.ObserveIssueStatus(ctx, observation)
	require.NoError(t, err)
	require.NoError(t, query.QueryRowContext(ctx, `SELECT pending_event_uid FROM import_mappings WHERE id=$1`, m.ID).Scan(&pendingUID))
	require.Nil(t, pendingUID)
	_, _, _, err = s.CloseIssue(ctx, f.Issue.ID, "done", "worker", "Completed locally", nil)
	require.NoError(t, err)
	_, err = s.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	}).ExecContext(ctx, `UPDATE issue_sync_status SET sync_started_at=NULL WHERE binding_id=$1`, b.ID)
	require.NoError(t, err)
	_, _, _, err = s.ReopenIssue(ctx, f.Issue.ID, "worker")
	require.NoError(t, err)
	_, _, _, err = s.CloseIssue(ctx, f.Issue.ID, "done", "worker", "Finished the example task", nil)
	require.NoError(t, err)
	var found bool
	for record, err := range s.ExportImportMappings(ctx, db.ExportFilter{ProjectID: &b.ProjectID}) {
		require.NoError(t, err)
		if record.ID == m.ID {
			found = true
			require.True(t, record.StatusOnly)
			require.NotNil(t, record.PendingEventUID)
			require.Equal(t, "42", *record.RemoteLocator)
		}
	}
	require.True(t, found)
	in.Remote = nil
	_, events, err = s.ChangeIssueStatusLink(ctx, in)
	require.NoError(t, err)
	require.Len(t, events, 1)
	_, err = s.ImportMappingBySource(ctx, b.ProjectID, b.SourceKey, "issue", "remote")
	require.ErrorIs(t, err, db.ErrNotFound)
	_, _, err = s.ChangeIssueStatusLink(ctx, in)
	require.ErrorIs(t, err, db.ErrNotFound)
	return nil
}

func statusLinkRegressions(t *testing.T, s db.Storage, backend Backend) {
	for _, lostClose := range []bool{false, true} {
		t.Run(fmt.Sprintf("direct_import_older_than_observation_%t", lostClose), func(t *testing.T) {
			ctx := t.Context()
			f, err := createIssueFixture(ctx, s, fmt.Sprintf("stale-direct-%t", lostClose), "Native", "worker", nil)
			require.NoError(t, err)
			b, err := s.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: f.Project.ID, Provider: "github", SourceKey: "github:stale-direct", RemoteID: "example", DisplayName: "Example", Config: []byte(`{"status_sync":"two-way"}`), IntervalSeconds: 60})
			require.NoError(t, err)
			at := f.Issue.CreatedAt.Add(time.Minute)
			remote := db.IssuePublicationRemote{ExternalID: "remote", Status: "open", RawStatus: new("open"), Version: at, SourceUpdatedAt: &at}
			m, _, err := s.ChangeIssueStatusLink(ctx, db.IssueStatusLink{Binding: b, Issue: f.Issue, Actor: "worker", Remote: &remote})
			require.NoError(t, err)
			sibling, err := s.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: f.Project.ID, Provider: "notion", SourceKey: "notion:stale-direct", RemoteID: "example", DisplayName: "Sibling", Config: []byte(`{"status_sync":"two-way"}`), IntervalSeconds: 60})
			require.NoError(t, err)
			other, _, err := s.ChangeIssueStatusLink(ctx, db.IssueStatusLink{Binding: sibling, Issue: f.Issue, Actor: "worker", Remote: &remote})
			require.NoError(t, err)
			_, ok, err := s.ClaimIssueSyncBinding(ctx, b.ID, b.Provider, at, at.Add(-time.Hour))
			require.NoError(t, err)
			require.True(t, ok)
			guard := db.IssueSyncImportGuard{BindingID: b.ID, Provider: b.Provider, StartedAt: at}
			status := "closed"
			if lostClose {
				status = "open"
			}
			obs := db.IssueStatusObservationParams{Guard: guard, MappingID: m.ID, ExternalID: m.ExternalID, IssueUID: f.Issue.UID, Observation: db.IssueStatusObservation{Raw: &status, Version: at.Add(2 * time.Minute)}, Status: status}
			_, _, err = s.(db.IssueStatusWriter).ObserveIssueStatus(ctx, obs)
			require.NoError(t, err)
			var closeEvent *db.Event
			if lostClose {
				_, closeEvent, _, err = s.CloseIssue(ctx, f.Issue.ID, "done", "worker", "Completed locally", nil)
				require.NoError(t, err)
			}
			query := s.(interface {
				QueryRowContext(context.Context, string, ...any) *sql.Row
			})
			var siblingPending *string
			require.NoError(t, query.QueryRowContext(ctx, `SELECT pending_event_uid FROM import_mappings WHERE id=$1`, other.ID).Scan(&siblingPending))
			require.NotNil(t, siblingPending)
			incoming := "open"
			if lostClose {
				incoming = "closed"
			}
			item := db.ImportItem{ExternalID: m.ExternalID, Title: "Remote", Author: "remote", Status: incoming, CreatedAt: at, UpdatedAt: at.Add(time.Minute)}
			if incoming == "closed" {
				item.ClosedReason = new("done")
				item.ClosedAt = &item.UpdatedAt
			}
			batch := db.ImportBatchParams{ProjectID: f.Project.ID, Source: b.SourceKey, Actor: "sync", Items: []db.ImportItem{item}}
			_, events, err := s.ImportBatch(ctx, batch)
			require.NoError(t, err)
			require.Empty(t, events)
			var siblingAfter *string
			require.NoError(t, query.QueryRowContext(ctx, `SELECT pending_event_uid FROM import_mappings WHERE id=$1`, other.ID).Scan(&siblingAfter))
			require.Equal(t, siblingPending, siblingAfter)
			current, err := s.IssueByID(ctx, f.Issue.ID)
			require.NoError(t, err)
			require.Equal(t, "closed", current.Status)
			state, err := s.(db.IssueStatusReader).IssueStatusMappingByID(ctx, guard, m.ID)
			require.NoError(t, err)
			require.NotNil(t, state.Mapping.SourceUpdatedAt)
			require.True(t, state.Mapping.SourceUpdatedAt.Equal(item.UpdatedAt))
			require.True(t, state.State.Observed.Version.Equal(at.Add(2*time.Minute)))
			if lostClose {
				require.Equal(t, closeEvent.UID, state.State.PendingEventUID)
				obs.Status = "closed"
				obs.Observation = db.IssueStatusObservation{Raw: new("closed"), Version: at.Add(3 * time.Minute)}
				obs.ServicedEventUID = f.Issue.UID
				_, _, err = s.(db.IssueStatusWriter).ObserveIssueStatus(ctx, obs)
				require.NoError(t, err)
				state, err = s.(db.IssueStatusReader).IssueStatusMappingByID(ctx, guard, m.ID)
				require.NoError(t, err)
				require.Equal(t, closeEvent.UID, state.State.PendingEventUID)
				obs.ServicedEventUID = closeEvent.UID
				_, _, err = s.(db.IssueStatusWriter).ObserveIssueStatus(ctx, obs)
				require.NoError(t, err)
				state, err = s.(db.IssueStatusReader).IssueStatusMappingByID(ctx, guard, m.ID)
				require.NoError(t, err)
				require.Empty(t, state.State.PendingEventUID)
			} else {
				batch.Items[0].UpdatedAt = at.Add(3 * time.Minute)
				_, events, err = s.ImportBatch(ctx, batch)
				require.NoError(t, err)
				require.Len(t, events, 1)
				current, err = s.IssueByID(ctx, f.Issue.ID)
				require.NoError(t, err)
				require.Equal(t, "open", current.Status)
			}
		})
	}
	t.Run("verified_clock_survives_local_edit", func(t *testing.T) {
		ctx := t.Context()
		f, err := createIssueFixture(ctx, s, "clock-project", "Original", "worker", nil)
		require.NoError(t, err)
		b, err := s.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: f.Project.ID, Provider: "github", SourceKey: "github:clock", RemoteID: "clock", DisplayName: "Clock", Config: []byte(`{"status_sync":"one-way"}`), IntervalSeconds: 60})
		require.NoError(t, err)
		at := f.Issue.CreatedAt.Add(-time.Hour)
		remote := db.IssuePublicationRemote{ExternalID: "clock-item", Status: "open", Version: at, SourceUpdatedAt: &at}
		_, _, err = s.ChangeIssueStatusLink(ctx, db.IssueStatusLink{Binding: b, Issue: f.Issue, Actor: "worker", Remote: &remote})
		require.NoError(t, err)
		title := "Local edit"
		_, err = s.EditIssueAtomic(ctx, db.EditIssueAtomicParams{IssueID: f.Issue.ID, Actor: "worker", Title: &title})
		require.NoError(t, err)
		closed := at.Add(time.Minute)
		_, _, err = s.ImportBatch(ctx, db.ImportBatchParams{ProjectID: f.Project.ID, Source: b.SourceKey, Actor: "sync", Items: []db.ImportItem{{ExternalID: remote.ExternalID, Title: "Remote", Author: "remote", Status: "closed", ClosedReason: new("done"), CreatedAt: at, UpdatedAt: closed, ClosedAt: &closed}}})
		require.NoError(t, err)
		issue, err := s.IssueByID(ctx, f.Issue.ID)
		require.NoError(t, err)
		require.Equal(t, "closed", issue.Status)
		require.Equal(t, title, issue.Title)
	})
	t.Run("expired_claim_unlink_fences_writer", func(t *testing.T) {
		ctx := t.Context()
		f, err := createIssueFixture(ctx, s, "claim-project", "Original", "worker", nil)
		require.NoError(t, err)
		b, err := s.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: f.Project.ID, Provider: "github", SourceKey: "github:claim", RemoteID: "claim", DisplayName: "Claim", Config: []byte(`{}`), IntervalSeconds: 60})
		require.NoError(t, err)
		remote := db.IssuePublicationRemote{ExternalID: "claim-item", Status: "open"}
		in := db.IssueStatusLink{Binding: b, Issue: f.Issue, Actor: "worker", Remote: &remote}
		m, _, err := s.ChangeIssueStatusLink(ctx, in)
		require.NoError(t, err)
		at := time.Now().UTC().Truncate(time.Millisecond)
		_, ok, err := s.ClaimIssueSyncBinding(ctx, b.ID, b.Provider, at, at.Add(-time.Hour))
		require.NoError(t, err)
		require.True(t, ok)
		b, err = s.DisableIssueSyncBindingByID(ctx, b.ID)
		require.NoError(t, err)
		in.Binding = b
		in.Remote = nil
		in.StaleBefore = at.Add(-time.Hour)
		_, _, err = s.ChangeIssueStatusLink(ctx, in)
		require.ErrorIs(t, err, db.ErrIssueSyncAlreadyRunning)
		_, err = s.(interface {
			ExecContext(context.Context, string, ...any) (sql.Result, error)
		}).ExecContext(ctx, `UPDATE issue_sync_status SET sync_started_at=$1 WHERE binding_id=$2`, at.Add(-2*time.Hour).Format(time.RFC3339Nano), b.ID)
		require.NoError(t, err)
		old := at.Add(-2 * time.Hour)
		_, _, err = s.ChangeIssueStatusLink(ctx, in)
		require.NoError(t, err)
		status, err := s.IssueSyncStatusByBinding(ctx, b.ID)
		require.NoError(t, err)
		require.Nil(t, status.SyncStartedAt)
		_, err = s.(db.IssueStatusReader).IssueStatusMappingByID(ctx, db.IssueSyncImportGuard{BindingID: b.ID, Provider: b.Provider, StartedAt: old}, m.ID)
		require.Error(t, err)
	})
	for _, viaImport := range []bool{false, true} {
		t.Run(fmt.Sprintf("inbound_status_survives_publication_recovery_import_%t", viaImport), func(t *testing.T) {
			ctx := t.Context()
			f, err := createIssueFixture(ctx, s, fmt.Sprintf("publish-project-%t", viaImport), "Original", "worker", nil)
			require.NoError(t, err)
			b, err := s.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: f.Project.ID, Provider: "github", SourceKey: "github:linked", RemoteID: "linked", DisplayName: "Linked", Config: []byte(`{"status_sync":"two-way"}`), IntervalSeconds: 60})
			require.NoError(t, err)
			_, err = s.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: f.Project.ID, Provider: "notion", SourceKey: "notion:publish", RemoteID: "publish", DisplayName: "Publish", Config: []byte(`{"status_sync":"two-way"}`), IntervalSeconds: 60})
			require.NoError(t, err)
			at := time.Now().UTC().Truncate(time.Millisecond)
			remote := db.IssuePublicationRemote{ExternalID: "linked-item", Status: "open", Version: at}
			link, _, err := s.ChangeIssueStatusLink(ctx, db.IssueStatusLink{Binding: b, Issue: f.Issue, Actor: "worker", Remote: &remote})
			require.NoError(t, err)
			p := s.(db.IssuePublicationStore)
			c, err := p.ClaimIssuePublication(ctx, db.IssuePublicationClaimParams{ProjectID: f.Project.ID, IssueID: f.Issue.ID, Provider: "notion", Now: at, StaleBefore: at.Add(-time.Hour)})
			require.NoError(t, err)
			attempt, err := p.BeginIssuePublication(ctx, c.Guard, publicationAttempt)
			require.NoError(t, err)
			_, ok, err := s.ClaimIssueSyncBinding(ctx, b.ID, b.Provider, at, at.Add(-time.Hour))
			require.NoError(t, err)
			require.True(t, ok)
			guard := db.IssueSyncImportGuard{BindingID: b.ID, Provider: b.Provider, StartedAt: at}
			raw := "closed"
			var events []db.Event
			if viaImport {
				closed := at.Add(time.Minute)
				_, events, err = s.ImportBatch(ctx, db.ImportBatchParams{ProjectID: f.Project.ID, Source: b.SourceKey, Actor: "sync", Items: []db.ImportItem{{ExternalID: link.ExternalID, Title: "Remote", Author: "remote", Status: "closed", ClosedReason: new("done"), ClosedAt: &closed, CreatedAt: at, UpdatedAt: closed}}})
			} else {
				_, events, err = s.(db.IssueStatusWriter).ObserveIssueStatus(ctx, db.IssueStatusObservationParams{Guard: guard, MappingID: link.ID, ExternalID: link.ExternalID, IssueUID: f.Issue.UID, Observation: db.IssueStatusObservation{Raw: &raw, Version: at.Add(time.Minute)}, Status: "closed"})
			}
			require.NoError(t, err)
			require.Len(t, events, 1)
			saved, err := p.PendingIssuePublication(ctx, f.Project.ID)
			require.NoError(t, err)
			require.Equal(t, events[0].UID, saved.PendingEventUID)
			records, err := CollectImportRecords(ctx, s, db.ExportFilter{})
			require.NoError(t, err)
			require.NoError(t, db.ValidateImportRecords(records), "pending status-only delivery must survive replay validation")
			later := at.Add(2 * time.Hour)
			recovery, err := p.ClaimIssuePublication(ctx, db.IssuePublicationClaimParams{ProjectID: f.Project.ID, IssueID: f.Issue.ID, Provider: "notion", Now: later, StaleBefore: later.Add(-time.Hour), Recovery: true})
			require.NoError(t, err)
			mapped, _, err := p.AttachIssuePublication(ctx, db.IssuePublicationAttach{Guard: recovery.Guard, AttemptUID: attempt.AttemptUID, Remote: publicationRemote(), Actor: "worker"})
			require.NoError(t, err)
			state, err := s.(db.IssueStatusReader).IssueStatusMappingByID(ctx, db.IssueSyncImportGuard{BindingID: recovery.Binding.ID, Provider: "notion", StartedAt: later}, mapped.ID)
			require.NoError(t, err)
			require.Equal(t, events[0].UID, state.State.PendingEventUID)
			records, err = CollectImportRecords(ctx, s, db.ExportFilter{})
			require.NoError(t, err)
			require.NoError(t, db.ValidateImportRecords(records), "attached pending delivery must survive replay validation")
			restored := backend.Open(t)
			t.Cleanup(func() { require.NoError(t, restored.Close()) })
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{NewInstance: true, PreserveIssueSyncBindingEnabled: true}))
			var replayed bool
			for record, err := range restored.ExportImportMappings(ctx, db.ExportFilter{}) {
				require.NoError(t, err)
				if record.ProjectID == f.Project.ID && record.Source == recovery.Binding.SourceKey && record.ExternalID == mapped.ExternalID {
					replayed = true
					require.NotNil(t, record.PendingEventUID)
					require.Equal(t, events[0].UID, *record.PendingEventUID)
				}
			}
			require.True(t, replayed)
			source, err := s.(db.IssueStatusReader).IssueStatusMappingByID(ctx, guard, link.ID)
			require.NoError(t, err)
			require.Empty(t, source.State.PendingEventUID)
		})
	}
}
