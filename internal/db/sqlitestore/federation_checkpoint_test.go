package sqlitestore

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
)

func TestIssueFoldCheckpointTail(t *testing.T) {
	store, project, issue := incrementalTestStore(t)
	ctx := t.Context()
	put := func(clock int64, payload string) string {
		e := incrementalRemoteEvent(t, project, issue.UID, "issue.updated", payload, clock)
		inserted, err := store.InsertRemoteEvent(ctx, project.ID, e)
		require.NoError(t, err)
		require.True(t, inserted)
		return e.EventUID
	}
	first := put(9_000_000_000_000, `{"title":"first"}`)
	require.NoError(t, store.MaterializeFederatedEvents(ctx, project.ID, []string{first}))
	var covered int64
	require.NoError(t, store.QueryRowContext(ctx, `SELECT covered_id FROM federation_issue_folds WHERE issue_uid=?`, issue.UID).Scan(&covered))
	put(9_000_000_000_001, `{"body":"between"}`)
	last := put(9_000_000_000_003, `{"title":"last"}`)
	tx, err := store.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	batch, err := db.PrepareIssueFoldBatch(ctx, tx, project.ID, []string{issue.UID}, nil, scanFederationFoldEvents)
	require.NoError(t, err)
	require.NotNil(t, batch)
	require.Len(t, batch.Events, 2)
	require.NoError(t, tx.Rollback())
	require.NoError(t, store.MaterializeFederatedEvents(ctx, project.ID, []string{last}))
	late := put(9_000_000_000_002, `{"title":"late"}`)
	require.NoError(t, store.MaterializeFederatedEvents(ctx, project.ID, []string{late}))
	var title, body string
	require.NoError(t, store.QueryRowContext(ctx, `SELECT title,body FROM issues WHERE uid=?`, issue.UID).Scan(&title, &body))
	require.Equal(t, "last", title)
	require.Equal(t, "between", body)
	var next int64
	require.NoError(t, store.QueryRowContext(ctx, `SELECT covered_id FROM federation_issue_folds WHERE issue_uid=?`, issue.UID).Scan(&next))
	require.Greater(t, next, covered)
	_, err = store.ExecContext(ctx, `DELETE FROM events WHERE uid=?`, first)
	require.NoError(t, err)
	var count int
	require.NoError(t, store.QueryRowContext(ctx, `SELECT count(*) FROM federation_issue_folds WHERE issue_uid=?`, issue.UID).Scan(&count))
	require.Zero(t, count)
}

func TestIssueFoldUpgrade64(t *testing.T) {
	ctx := t.Context()
	file := filepath.Join(t.TempDir(), "upgrade.db")
	store, err := Open(ctx, file)
	require.NoError(t, err)
	_, err = store.ExecContext(ctx, dropIssueFoldForTest+`UPDATE meta SET value='64' WHERE key='schema_version'`)
	require.NoError(t, err)
	require.NoError(t, store.Close())
	require.NoError(t, UpgradeInPlace(ctx, file))
	reopened, err := Open(ctx, file)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	var count int
	require.NoError(t, reopened.QueryRowContext(ctx, `SELECT count(*) FROM federation_issue_folds`).Scan(&count))
	require.Zero(t, count)
}

func TestIssueFoldCheckpointSurvivesClaim(t *testing.T) {
	store, project, issue := incrementalTestStore(t)
	ctx := t.Context()
	claim, err := store.AcquireClaim(ctx, db.AcquireClaimParams{
		ProjectID: project.ID, IssueRef: issue.ShortID, ClaimKind: "hard", Purpose: "edit",
		Principal: db.ClaimPrincipal{HolderInstanceUID: store.InstanceUID(), Holder: "tester", ClientKind: "cli"},
		Now:       time.Now().UTC(),
	})
	require.NoError(t, err)
	require.True(t, claim.Granted)
	require.NotNil(t, claim.Event)
	require.Equal(t, "claim.acquired", claim.Event.Type)
	for i, title := range []string{"first", "second"} {
		e := incrementalRemoteEvent(t, project, issue.UID, "issue.updated", `{"title":"`+title+`"}`, 9_000_000_000_000+int64(i))
		inserted, err := store.InsertRemoteEvent(ctx, project.ID, e)
		require.NoError(t, err)
		require.True(t, inserted)
		require.NoError(t, store.MaterializeFederatedEvents(ctx, project.ID, []string{e.EventUID}))
		var covered, actual string
		require.NoError(t, store.QueryRowContext(ctx, `SELECT e.uid,i.title FROM federation_issue_folds f
 JOIN events e ON e.id=f.covered_id JOIN issues i ON i.uid=f.issue_uid WHERE f.issue_uid=?`, issue.UID).Scan(&covered, &actual))
		require.Equal(t, e.EventUID, covered)
		require.Equal(t, title, actual)
	}
}

func issueFoldFixture(t testing.TB) dbtest.IssueFoldFixture {
	t.Helper()
	store, err := Open(t.Context(), filepath.Join(t.TempDir(), "fold.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(t.Context(), "fold-project")
	require.NoError(t, err)
	return dbtest.IssueFoldFixture{Store: store, Project: project, Scan: scanFederationFoldEvents, History: federationFoldEventsForIssues}
}

func TestIssueFoldWidePage(t *testing.T) {
	issueFoldFixture(t).CheckIssueFoldPage(t)
}

func BenchmarkIssueFoldPage(b *testing.B) {
	issueFoldFixture(b).BenchmarkIssueFoldPage(b)
}

func TestIssueFoldExcludesUnpreparedClaimAudits(t *testing.T) {
	store, project, issue := incrementalTestStore(t)
	ctx := t.Context()
	peer, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "peer", Author: "worker"})
	require.NoError(t, err)
	claim, err := store.AcquireClaim(ctx, db.AcquireClaimParams{
		ProjectID: project.ID, IssueRef: issue.ShortID, ClaimKind: "hard",
		Principal: db.ClaimPrincipal{HolderInstanceUID: store.InstanceUID(), Holder: "other", ClientKind: "cli"},
		Now:       time.Now().UTC(),
	})
	require.NoError(t, err)
	require.True(t, claim.Granted)

	// The hub inserts an audit between the two writes to the claimed issue.
	// The final event alone cannot prove that the whole prefix was folded.
	var page []db.FederationIngestEvent
	for i, target := range []string{issue.UID, peer.UID, issue.UID} {
		e := incrementalRemoteEvent(t, project, target, "issue.updated", `{"issue_uid":"`+target+`","title":"updated"}`, 9_000_000_000_000+int64(i))
		page = append(page, db.FederationIngestEvent{SourceEventID: int64(i + 1), Event: e})
	}
	result, err := store.IngestFederationEvents(ctx, db.FederationIngestParams{ProjectID: project.ID, SpokeInstanceUID: page[0].Event.OriginInstanceUID, Events: page})
	require.NoError(t, err)
	require.Equal(t, len(page), result.Accepted)
	var audits int
	require.NoError(t, store.QueryRowContext(ctx, `SELECT COUNT(*) FROM events WHERE issue_uid=? AND type='claim.violated'`, issue.UID).Scan(&audits))
	require.Positive(t, audits)
	var checkpoint string
	require.NoError(t, store.QueryRowContext(ctx, `SELECT issue_uid FROM federation_issue_folds WHERE issue_uid IN (?,?)`, issue.UID, peer.UID).Scan(&checkpoint))
	require.Equal(t, peer.UID, checkpoint)
	var count int
	require.NoError(t, store.QueryRowContext(ctx, `SELECT COUNT(*) FROM federation_issue_folds WHERE issue_uid=?`, issue.UID).Scan(&count))
	require.Zero(t, count)
}
