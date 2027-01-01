package dbtest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func leaseTask(t *testing.T, store db.Storage, issue db.Issue, holder db.ClaimPrincipal) {
	t.Helper()
	result, err := store.AcquireClaim(t.Context(), db.AcquireClaimParams{ProjectID: issue.ProjectID, IssueRef: issue.UID, Principal: holder, ClaimKind: "hard"})
	require.NoError(t, err)
	require.True(t, result.Granted)
}

func checkProviderCloseReleasesClaim(t *testing.T, store db.Storage) error {
	for _, path := range []string{"batch", "observation"} {
		t.Run(path, func(t *testing.T) {
			ctx := t.Context()
			f, err := CreateIssueFixture(ctx, store, path, "Mapped task", "worker", nil)
			require.NoError(t, err)
			_, err = store.EnableProjectFederation(ctx, f.Project.ID, "worker")
			require.NoError(t, err)
			b, err := store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{
				ProjectID: f.Project.ID, Provider: "github", SourceKey: "github:example-repository", RemoteID: "example-repository",
				DisplayName: "example-owner/example-repo", Config: []byte(`{}`), IntervalSeconds: 60})
			require.NoError(t, err)
			m, err := store.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: f.Project.ID, Source: b.SourceKey, ObjectType: "issue", ExternalID: "issue-id:123", IssueID: &f.Issue.ID})
			require.NoError(t, err)
			at := f.Issue.CreatedAt.Add(time.Hour)
			_, ok, err := store.ClaimIssueSyncBinding(ctx, b.ID, b.Provider, at, at.Add(-time.Hour))
			require.NoError(t, err)
			require.True(t, ok)
			leaseTask(t, store, f.Issue, db.ClaimPrincipal{HolderInstanceUID: MustUID(t), Holder: "alice"})
			syncStatus := func(status, reason string, version time.Time) []db.Event {
				t.Helper()
				var events []db.Event
				if path == "batch" {
					item := db.ImportItem{ExternalID: m.ExternalID, Title: f.Issue.Title, Author: f.Issue.Author, CreatedAt: f.Issue.CreatedAt, UpdatedAt: version, Status: status}
					if status == "closed" {
						item.ClosedReason = &reason
						item.ClosedAt = &version
					}
					_, events, err = store.ImportBatch(ctx, db.ImportBatchParams{ProjectID: f.Project.ID, Source: b.SourceKey, Actor: "sync", Items: []db.ImportItem{item}})
				} else {
					_, events, err = store.(db.IssueStatusWriter).ObserveIssueStatus(ctx, db.IssueStatusObservationParams{
						Guard: db.IssueSyncImportGuard{BindingID: b.ID, Provider: b.Provider, StartedAt: at}, MappingID: m.ID, ExternalID: m.ExternalID, IssueUID: f.Issue.UID,
						Observation: db.IssueStatusObservation{Raw: &status, Version: version}, Status: status, ClosedReason: reason})
				}
				require.NoError(t, err)
				issue, err := store.IssueByID(ctx, f.Issue.ID)
				require.NoError(t, err)
				require.Equal(t, status, issue.Status)
				return events
			}
			events := syncStatus("closed", "wontfix", at)
			events = append(events, syncStatus("open", "", at.Add(time.Minute))...)
			assert.NoError(t, store.CheckClaimGate(ctx, db.ClaimGateParams{ProjectID: f.Project.ID, IssueRef: f.Issue.UID, Principal: db.ClaimPrincipal{HolderInstanceUID: store.InstanceUID(), Holder: "bob"}}))
			var claims []string
			for _, event := range events {
				if event.Type == "claim.released" || event.Type == "claim.violated" {
					claims = append(claims, event.Type)
				}
			}
			assert.Equal(t, []string{"claim.released"}, claims)
		})
	}
	return nil
}
