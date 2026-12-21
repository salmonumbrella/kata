package pgstore

import (
	"encoding/json/jsontext"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
)

func checkpointSnapshot(t *testing.T, f *federationGroupFixture, issue string, counter int64, title string) db.RemoteEvent {
	t.Helper()
	shortID := strings.ToLower(issue[len(issue)-4:])
	payload := jsontext.Value(`{"uid":"` + issue + `","short_id":"` + shortID + `","title":"` + title + `","body":"",` +
		`"author":"remote","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`)
	return projectionSnapshotEvent(t, f.first, issue, f.origin, counter, payload)
}

func TestIssueFoldCheckpointTail(t *testing.T) {
	f := newFederationGroupFixture(t)
	ctx := t.Context()
	uid := f.seedIssue(t, f.first, 1)
	var event string
	require.NoError(t, f.store.QueryRowContext(ctx, `SELECT uid FROM events WHERE issue_uid=$1`, uid).Scan(&event))
	require.NoError(t, f.store.MaterializeFederatedEvents(ctx, f.first.ID, []string{event}))
	var covered int64
	require.NoError(t, f.store.QueryRowContext(ctx, `SELECT covered_id FROM federation_issue_folds WHERE issue_uid=$1`, uid).Scan(&covered))
	require.Positive(t, covered)
	next := checkpointSnapshot(t, f, uid, 2, "changed")
	inserted, err := f.store.InsertRemoteEvent(ctx, f.first.ID, next)
	require.NoError(t, err)
	require.True(t, inserted)
	tx, err := f.store.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	batch, err := db.PrepareIssueFoldBatch(ctx, tx, f.first.ID, []string{uid}, nil, scanFederationFoldEvents)
	require.NoError(t, err)
	require.NotNil(t, batch)
	require.Len(t, batch.Events, 1)
	require.Equal(t, "changed", batch.Projection.Issues[uid].Title)
	require.NoError(t, tx.Rollback())
	_, err = f.store.ExecContext(ctx, `UPDATE events SET actor='changed' WHERE uid=$1`, event)
	require.NoError(t, err)
	var count int
	require.NoError(t, f.store.QueryRowContext(ctx, `SELECT count(*) FROM federation_issue_folds WHERE issue_uid=$1`, uid).Scan(&count))
	require.Zero(t, count)
}

func issueFoldFixture(t testing.TB) dbtest.IssueFoldFixture {
	t.Helper()
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	dsn, cleanup := defaultSchemaTemplate.NewDatabase(t, t.Context())
	t.Cleanup(cleanup)
	store, err := Open(t.Context(), dsn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(t.Context(), "fold-project")
	require.NoError(t, err)
	return dbtest.IssueFoldFixture{Store: store, Project: project, Scan: scanFederationFoldEvents, History: federationFoldEventsForIssues}
}

func TestIssueFoldWidePage(t *testing.T) {
	ParallelTestSlot(t)
	issueFoldFixture(t).CheckIssueFoldPage(t)
}

func BenchmarkIssueFoldPage(b *testing.B) {
	issueFoldFixture(b).BenchmarkIssueFoldPage(b)
}

func TestIssueFoldDelayedLowerID(t *testing.T) {
	f := newFederationGroupFixture(t)
	ctx := t.Context()
	issue := f.seedIssue(t, f.first, 1)

	// Sequence allocation is independent of commit order. Hold an earlier
	// allocation while a second transaction inserts and checkpoints a page.
	delayed, err := f.store.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = delayed.Rollback() }()
	var earlier int64
	require.NoError(t, delayed.QueryRowContext(ctx, `SELECT nextval(pg_get_serial_sequence('events','id'))`).Scan(&earlier))
	page := checkpointSnapshot(t, f, issue, 2, "page")
	inserted, err := f.store.InsertRemoteEvent(ctx, f.first.ID, page)
	require.NoError(t, err)
	require.True(t, inserted)
	require.NoError(t, f.store.MaterializeFederatedEvents(ctx, f.first.ID, []string{page.EventUID}))
	var covered int64
	require.NoError(t, f.store.QueryRowContext(ctx, `SELECT covered_id FROM federation_issue_folds WHERE issue_uid=$1`, issue).Scan(&covered))
	require.Greater(t, covered, earlier)
	late := checkpointSnapshot(t, f, issue, 3, "delayed")
	_, err = delayed.ExecContext(ctx, `INSERT INTO events(id,uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash,created_at)
 OVERRIDING SYSTEM VALUE VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`,
		earlier, late.EventUID, f.origin, f.first.ID, f.first.Name, issue, late.Type, late.Actor, string(late.Payload), late.HLCPhysicalMS, late.HLCCounter, late.ContentHash, "2026-05-23T12:00:00.000Z")
	require.NoError(t, err)
	require.NoError(t, delayed.Commit())
	require.NoError(t, f.store.MaterializeFederatedEvents(ctx, f.first.ID, []string{late.EventUID}))
	var title string
	require.NoError(t, f.store.QueryRowContext(ctx, `SELECT title FROM issues WHERE uid=$1`, issue).Scan(&title))
	require.Equal(t, "delayed", title)
}
