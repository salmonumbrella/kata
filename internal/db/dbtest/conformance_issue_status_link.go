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

func roamBinding(projectID int64) db.UpsertIssueSyncBindingParams {
	return db.UpsertIssueSyncBindingParams{ProjectID: projectID, Provider: "roam-research", SourceKey: "roam-research:notes", RemoteID: "notes", DisplayName: "Notes", Config: []byte(`{"status_sync":"outbound"}`), IntervalSeconds: 60}
}

func checkIssueStatusLink(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	f, err := CreateIssueFixture(ctx, store, "example-project", "Existing issue", "worker", nil)
	require.NoError(t, err)
	b, err := store.UpsertIssueSyncBinding(ctx, roamBinding(f.Project.ID))
	require.NoError(t, err)
	links := store.(db.IssueStatusLinkStore)
	now := time.Now().UTC().Truncate(time.Millisecond)
	params := db.IssueStatusLinkParams{
		ProjectID: f.Project.ID, ProjectUID: f.Project.UID, IssueID: f.Issue.ID, IssueUID: f.Issue.UID,
		Actor: "operator", ExternalID: "ab_C-12", StaleBefore: now.Add(-30 * time.Minute),
	}
	m, events, err := links.LinkIssueStatus(ctx, params)
	require.NoError(t, err)
	require.Equal(t, b.SourceKey, m.Source)
	require.Equal(t, params.ExternalID, m.ExternalID)
	require.Len(t, events, 1)
	require.Equal(t, "issue.sync_linked", events[0].Type)
	require.Equal(t, "operator", events[0].Actor)
	require.Equal(t, &f.Issue.UID, events[0].IssueUID)
	require.Contains(t, events[0].Payload, params.ExternalID)
	repeated, events, err := links.LinkIssueStatus(ctx, params)
	require.NoError(t, err)
	require.Equal(t, m.ID, repeated.ID)
	require.Empty(t, events)

	conflict := params
	conflict.ExternalID = "other"
	_, _, err = links.LinkIssueStatus(ctx, conflict)
	require.ErrorIs(t, err, db.ErrImportValidation)
	other, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: f.Project.ID, Title: "Other", Author: "worker"})
	require.NoError(t, err)
	conflict = params
	conflict.IssueID, conflict.IssueUID = other.ID, other.UID
	_, _, err = links.LinkIssueStatus(ctx, conflict)
	require.ErrorIs(t, err, db.ErrImportValidation)
	_, _, err = store.CreateExternalRootBinding(ctx, db.CreateExternalRootBindingParams{
		ProjectID: f.Project.ID, IssueID: other.ID, ConnectorInstance: "notes", ExternalRootKey: "example-root",
		ExternalAccountKey: "example-account", Actor: "worker", ReceiveCommentsAfter: now,
	})
	require.NoError(t, err)
	conflict.ExternalID = "other"
	_, _, err = links.LinkIssueStatus(ctx, conflict)
	require.ErrorIs(t, err, db.ErrExternalRootIssueSyncConflict)

	_, claimed, err := store.ClaimIssueSyncBinding(ctx, b.ID, b.Provider, now, params.StaleBefore)
	require.NoError(t, err)
	require.True(t, claimed)
	guard := db.IssueSyncImportGuard{BindingID: b.ID, Provider: b.Provider, StartedAt: now}
	reader := store.(db.IssueStatusReader)
	read := func() db.IssueStatusMapping {
		v, err := reader.IssueStatusMappingByID(ctx, guard, m.ID)
		require.NoError(t, err)
		return v
	}
	require.Empty(t, read().State.PendingEventUID, "link never queues an initial write")
	_, closeEvent, _, err := store.CloseIssue(ctx, f.Issue.ID, "done", "worker", "Completed task", nil)
	require.NoError(t, err)
	require.Equal(t, closeEvent.UID, read().State.PendingEventUID)
	params.ExternalID = ""
	_, _, err = links.UnlinkIssueStatus(ctx, params)
	require.ErrorIs(t, err, db.ErrIssueSyncAlreadyRunning)
	require.Equal(t, closeEvent.UID, read().State.PendingEventUID)
	require.NoError(t, store.RenewIssueSyncClaim(ctx, b.ID, now, now.Add(50*time.Minute)))
	params.StaleBefore = now.Add(30 * time.Minute)
	_, _, err = links.UnlinkIssueStatus(ctx, params)
	require.ErrorIs(t, err, db.ErrIssueSyncAlreadyRunning, "renewal keeps an old claim live")
	require.NoError(t, store.(db.IssuePublicationStore).ReleaseIssuePublication(ctx, db.IssuePublicationGuard{ProjectID: f.Project.ID, BindingID: b.ID, StartedAt: now}))
	unlinked, events, err := links.UnlinkIssueStatus(ctx, params)
	require.NoError(t, err)
	require.Equal(t, m.ID, unlinked.ID)
	require.Len(t, events, 1)
	require.Equal(t, "issue.sync_unlinked", events[0].Type)
	require.Contains(t, events[0].Payload, m.ExternalID)
	_, err = store.ImportMappingBySource(ctx, b.ProjectID, b.SourceKey, "issue", m.ExternalID)
	require.ErrorIs(t, err, db.ErrNotFound)
	_, _, err = links.UnlinkIssueStatus(ctx, params)
	require.ErrorIs(t, err, db.ErrNotFound)
	_, err = store.DisableIssueSyncBindingByID(ctx, b.ID)
	require.NoError(t, err)
	params.ExternalID = m.ExternalID
	_, _, err = links.LinkIssueStatus(ctx, params)
	require.ErrorIs(t, err, db.ErrIssueSyncNotEnabled)
	spoke, err := CreateIssueFixture(ctx, store, "spoke-project", "On a spoke", "worker", nil)
	require.NoError(t, err)
	params.ProjectID, params.ProjectUID = spoke.Project.ID, spoke.Project.UID
	params.IssueID, params.IssueUID = spoke.Issue.ID, spoke.Issue.UID
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: spoke.Project.ID, Role: db.FederationRoleSpoke, HubProjectUID: "01ARZ3NDEKTSV4RRFFQ69G5FAW",
		HubProjectID: 42, HubURL: "https://daemon.example", Enabled: true,
	})
	require.NoError(t, err)
	_, _, err = links.LinkIssueStatus(ctx, params)
	require.ErrorIs(t, err, db.ErrIssueSyncFederationBinding)
	return nil
}

func checkIssueStatusLinkOwnership(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	now := time.Now().UTC()
	for _, stage := range []string{"before", "legacy", "move"} {
		t.Run(stage, func(t *testing.T) {
			f, err := CreateIssueFixture(ctx, store, "project-"+stage, "Existing issue", "worker", nil)
			require.NoError(t, err)
			p := roamBinding(f.Project.ID)
			if stage == "legacy" {
				// Simulate an import made before this source was reserved.
				sqlStore := store.(interface {
					ExecContext(context.Context, string, ...any) (sql.Result, error)
				})
				_, err = sqlStore.ExecContext(ctx, `INSERT INTO import_mappings(source,external_id,object_type,project_id,issue_id) VALUES($1,'block','issue',$2,$3)`, p.SourceKey, p.ProjectID, f.Issue.ID)
				require.NoError(t, err)
				_, err = store.UpsertIssueSyncBinding(ctx, p)
				require.NoError(t, err)
				m, _, err := store.(db.IssueStatusLinkStore).UnlinkIssueStatus(ctx, db.IssueStatusLinkParams{ProjectID: f.Project.ID, ProjectUID: f.Project.UID, IssueID: f.Issue.ID, IssueUID: f.Issue.UID, Actor: "worker", StaleBefore: now.Add(-time.Hour)})
				require.NoError(t, err)
				require.Equal(t, "block", m.ExternalID)
				return
			}
			if stage == "move" {
				b, err := store.UpsertIssueSyncBinding(ctx, p)
				require.NoError(t, err)
				_, err = CreateStatusMapping(ctx, store, f, b, "block")
				require.NoError(t, err)
				target, err := store.CreateProject(ctx, "target-project")
				require.NoError(t, err)
				_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: f.Issue.ID, FromProjectID: p.ProjectID, ToProjectID: target.ID, IfMatchRev: f.Issue.Revision, Actor: "worker"})
				require.ErrorAs(t, err, new(*db.IssueMoveSyncError))
				return
			}
			_, _, err = store.ImportBatch(ctx, db.ImportBatchParams{ProjectID: p.ProjectID, Source: p.SourceKey, Actor: "worker", Items: []db.ImportItem{{ExternalID: "block", Title: "Imported", Author: "worker", Status: "open", CreatedAt: now, UpdatedAt: now}}})
			assert.ErrorIs(t, err, db.ErrImportValidation)
			_, err = store.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: p.ProjectID, Source: p.SourceKey, ExternalID: "other", ObjectType: "issue", IssueID: &f.Issue.ID})
			assert.ErrorIs(t, err, db.ErrImportValidation)
		})
	}
	return nil
}

// CreateStatusMapping uses an explicit link for Roam and an import mapping for other providers.
func CreateStatusMapping(ctx context.Context, store db.Storage, f IssueFixture, b db.IssueSyncBinding, externalID string) (db.ImportMapping, error) {
	if b.Provider == "roam-research" {
		mapping, _, err := store.(db.IssueStatusLinkStore).LinkIssueStatus(ctx, db.IssueStatusLinkParams{ProjectID: f.Project.ID, ProjectUID: f.Project.UID, IssueID: f.Issue.ID, IssueUID: f.Issue.UID, Actor: "worker", ExternalID: externalID, StaleBefore: time.Now().Add(-time.Hour)})
		return mapping, err
	}
	return store.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: f.Project.ID, Source: b.SourceKey, ExternalID: externalID, ObjectType: "issue", IssueID: &f.Issue.ID})
}

func checkIssueStatusLinkAcrossProjects(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	for _, name := range []string{"first-project", "second-project"} {
		f, err := CreateIssueFixture(ctx, store, name, "Existing issue", "worker", nil)
		require.NoError(t, err)
		b, err := store.UpsertIssueSyncBinding(ctx, roamBinding(f.Project.ID))
		require.NoError(t, err)
		_, err = CreateStatusMapping(ctx, store, f, b, "shared-block")
		if name == "first-project" {
			require.NoError(t, err)
		} else {
			require.ErrorIs(t, err, db.ErrImportValidation)
			require.ErrorContains(t, err, "shared-block")
			require.NotContains(t, err.Error(), "first-project")
		}
	}
	return nil
}

func checkIssueStatusOutboundImport(t *testing.T, store db.Storage) error {
	for _, path := range []string{"import", "observation"} {
		t.Run(path, func(t *testing.T) {
			ctx := t.Context()
			f, err := CreateIssueFixture(ctx, store, "project-"+path, "Mapped task", "worker", nil)
			require.NoError(t, err)
			roam, err := store.UpsertIssueSyncBinding(ctx, roamBinding(f.Project.ID))
			require.NoError(t, err)
			_, err = CreateStatusMapping(ctx, store, f, roam, "block-"+path)
			require.NoError(t, err)
			gh, err := store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{
				ProjectID: f.Project.ID, Provider: "github", SourceKey: "github:" + path, RemoteID: path,
				DisplayName: "example-owner/example-repo", Config: []byte(`{"status_sync":"one-way"}`), IntervalSeconds: 60,
			})
			require.NoError(t, err)
			m, err := CreateStatusMapping(ctx, store, f, gh, "issue-id:1")
			require.NoError(t, err)
			_, _, _, err = store.CloseIssue(ctx, f.Issue.ID, "done", "worker", "Completed task", nil)
			require.NoError(t, err)
			_, _, _, err = store.ReopenIssue(ctx, f.Issue.ID, "worker")
			require.NoError(t, err)
			pending := func() int {
				t.Helper()
				n, err := store.(db.IssueStatusSummaryReader).CountPendingIssueStatuses(ctx, roam.ID)
				require.NoError(t, err)
				return n
			}
			at := f.Issue.CreatedAt.Add(time.Hour)
			item := db.ImportItem{ExternalID: m.ExternalID, Title: "Updated task", Author: "worker", CreatedAt: f.Issue.CreatedAt, UpdatedAt: at, Status: "open"}
			batch := db.ImportBatchParams{ProjectID: f.Project.ID, Source: gh.SourceKey, Actor: "github-sync", SourceOwnsContent: true, Items: []db.ImportItem{item}}
			_, _, err = store.ImportBatch(ctx, batch)
			require.NoError(t, err)
			require.Equal(t, 1, pending(), "matching reopen must survive")
			at = at.Add(time.Hour)
			if path == "import" {
				reason := "done"
				batch.Items[0].Status, batch.Items[0].ClosedReason = "closed", &reason
				batch.Items[0].UpdatedAt, batch.Items[0].ClosedAt = at, &at
				_, _, err = store.ImportBatch(ctx, batch)
				require.NoError(t, err)
			} else {
				_, claimed, err := store.ClaimIssueSyncBinding(ctx, gh.ID, gh.Provider, at, at.Add(-time.Hour))
				require.NoError(t, err)
				require.True(t, claimed)
				raw := "closed"
				_, _, err = store.(db.IssueStatusWriter).ObserveIssueStatus(ctx, db.IssueStatusObservationParams{
					Guard:     db.IssueSyncImportGuard{BindingID: gh.ID, Provider: gh.Provider, StartedAt: at},
					MappingID: m.ID, ExternalID: m.ExternalID, IssueUID: f.Issue.UID, Status: "closed",
					Observation: db.IssueStatusObservation{Raw: &raw, Version: at},
				})
				require.NoError(t, err)
			}
			issue, err := store.IssueByID(ctx, f.Issue.ID)
			require.NoError(t, err)
			require.Equal(t, "closed", issue.Status)
			require.Zero(t, pending(), "provider close supersedes the pending Roam reopen")
		})
	}
	return nil
}
