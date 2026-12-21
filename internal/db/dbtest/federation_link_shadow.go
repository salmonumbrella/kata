package dbtest

import (
	"context"
	"database/sql"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/uid"
)

// CheckFederationLinkShadow exercises the same interrupted backfill on both stores.
func CheckFederationLinkShadow(t *testing.T, store interface {
	db.Storage
	BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error)
}, project db.Project) {
	t.Helper()
	ctx := t.Context()
	from, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "source", Author: "worker"})
	require.NoError(t, err)
	to, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "target", Author: "worker"})
	require.NoError(t, err)
	_, _, err = store.CreateLinkAndEvent(ctx, db.CreateLinkParams{FromIssueID: from.ID, ToIssueID: to.ID, Type: "blocks", Author: "worker"}, db.LinkEventParams{EventType: "issue.linked", EventIssueID: from.ID, FromUID: from.UID, ToUID: to.UID, Actor: "worker"})
	require.NoError(t, err)
	begin := func() *sql.Tx {
		tx, err := store.BeginTx(ctx, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = tx.Rollback() })
		return tx
	}
	other, err := store.CreateProject(ctx, "other-move")
	require.NoError(t, err)
	tx := begin()
	for _, kind := range []string{"issue.moved", "sync.reset_required"} {
		id, err := uid.New()
		require.NoError(t, err)
		_, err = tx.ExecContext(ctx, `INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash) VALUES($1,$2,$3,$4,$5,$6,'worker','{}',1,0,$7)`, id, store.InstanceUID(), other.ID, other.Name, id, kind, strings.Repeat("a", 64))
		require.NoError(t, err)
	}
	var event db.FoldEvent
	var payload string
	require.NoError(t, tx.QueryRowContext(ctx, `SELECT uid,origin_instance_uid,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter FROM events WHERE type='issue.linked' AND issue_uid=$1`, from.UID).Scan(&event.UID, &event.OriginInstanceUID, &event.IssueUID, &event.Type, &event.Actor, &payload, &event.HLCPhysicalMS, &event.HLCCounter))
	event.Payload = []byte(payload)
	event.ProjectUID = project.UID
	count := func(tx *sql.Tx, want int) {
		var n int
		require.NoError(t, tx.QueryRowContext(ctx, `SELECT count(*) FROM federation_link_operations WHERE event_uid=$1`, event.UID).Scan(&n))
		require.Equal(t, want, n)
	}
	count(tx, 1)
	_, err = tx.ExecContext(ctx, `DELETE FROM federation_link_operations WHERE event_uid=$1`, event.UID)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
	ids := map[string]int64{from.UID: from.ID}
	for i := range 3 {
		tx = begin()
		if i == 1 {
			count(tx, 0)
		}
		if i == 2 {
			ids[to.UID] = to.ID
		}
		events := []db.FoldEvent{event}
		projection, shadow, err := db.PrepareFederationLinkShadow(ctx, tx, events)
		require.NoError(t, err)
		require.Equal(t, db.FoldEvents(events).Links, projection.Links)
		require.NoError(t, shadow.Publish(ctx, tx, []int64{project.ID}, nil, ids))
		count(tx, 1)
		var coverage, winnerScope string
		require.NoError(t, tx.QueryRowContext(ctx, `SELECT c.scope,s.scope FROM federation_link_coverage c JOIN federation_link_state s ON s.event_uid=$1 WHERE c.project_id=$2`, event.UID, project.ID).Scan(&coverage, &winnerScope))
		require.Len(t, coverage, 64)
		require.Equal(t, coverage, winnerScope)
		var missing bool
		require.NoError(t, tx.QueryRowContext(ctx, `SELECT pending_to FROM federation_link_state WHERE from_uid=$1 AND to_uid=$2`, from.UID, to.UID).Scan(&missing))
		require.Equal(t, i < 2, missing)
		if i == 1 {
			// The endpoint now exists but its durable pending bit has not
			// yet been consumed. Simulate its arrival after publication.
			_, err = tx.ExecContext(ctx, `INSERT INTO federation_link_arrivals(project_id,issue_uid) VALUES($1,$2)`, project.ID, to.UID)
			require.NoError(t, err)
			scope := db.FederationLinkScope{{FromUID: to.UID, Type: "parent"}: {}}
			ops, ready, err := db.IndexedFederationLinks(ctx, tx, []int64{project.ID}, scope)
			require.NoError(t, err)
			require.True(t, ready)
			require.Len(t, ops, 1)
			require.True(t, scope.Contains(db.FoldLinkKey{FromUID: from.UID, ToUID: to.UID, Type: "blocks"}))
			wide := db.FederationLinkScope{}
			for i := range 400 {
				wide[db.FoldLinkKey{FromUID: strconv.Itoa(i), Type: "parent"}] = struct{}{}
			}
			_, ready, err = db.IndexedFederationLinks(ctx, tx, []int64{project.ID}, wide)
			require.NoError(t, err)
			require.False(t, ready, "pending expansion exceeded the scoped query budget")
		}
		if i == 0 {
			require.NoError(t, tx.Rollback())
		} else {
			require.NoError(t, tx.Commit())
		}
	}
	for _, refresh := range []bool{false, true} {
		tx = begin()
		_, err = tx.ExecContext(ctx, `UPDATE events SET type='issue.snapshot',payload='{}' WHERE uid=$1`, event.UID)
		require.NoError(t, err)
		if refresh {
			require.NoError(t, db.RefreshFederationLinkEvent(ctx, tx, event.UID, "issue.snapshot"))
		} else {
			require.NoError(t, db.BackfillFederationLinkIndex(ctx, tx, []int64{project.ID}))
		}
		count(tx, 0)
		var n int
		require.NoError(t, tx.QueryRowContext(ctx, `SELECT count(*) FROM federation_link_candidates WHERE event_uid=$1`, event.UID).Scan(&n))
		require.Zero(t, n)
		require.NoError(t, tx.Rollback())
	}
	tx = begin()
	_, err = tx.ExecContext(ctx, `UPDATE events SET issue_uid=$1 WHERE project_id=$2 AND type='issue.moved'`, from.UID, other.ID)
	require.NoError(t, err)
	require.NoError(t, db.BackfillFederationLinkIndex(ctx, tx, []int64{project.ID}))
	_, eligible, err := db.IndexedFederationLinks(ctx, tx, []int64{project.ID}, db.FederationLinkScope{{FromUID: from.UID, Type: "parent"}: {}})
	require.NoError(t, err)
	require.False(t, eligible, "external move changed group eligibility")
	require.NoError(t, tx.Rollback())
	tx = begin()
	_, err = tx.ExecContext(ctx, `UPDATE federation_link_operations SET operations='[]' WHERE event_uid=$1`, event.UID)
	require.NoError(t, err)
	_, ready, err := db.IndexedFederationLinks(ctx, tx, []int64{project.ID}, db.FederationLinkScope{{FromUID: from.UID, ToUID: to.UID, Type: "blocks"}: {}})
	require.NoError(t, err)
	require.False(t, ready)
	projection, shadow, err := db.PrepareFederationLinkShadow(ctx, tx, []db.FoldEvent{event})
	require.NoError(t, err)
	require.Equal(t, db.FoldEvents([]db.FoldEvent{event}).Links, projection.Links)
	require.NoError(t, shadow.Publish(ctx, tx, []int64{project.ID}, nil, ids))
	var repaired string
	require.NoError(t, tx.QueryRowContext(ctx, `SELECT operations FROM federation_link_operations WHERE event_uid=$1`, event.UID).Scan(&repaired))
	require.NotEqual(t, "[]", repaired)
	require.NoError(t, db.InvalidateFederationLinkGroup(ctx, tx, nil, project.ID, true))
	var retired int
	require.NoError(t, tx.QueryRowContext(ctx, `SELECT count(*) FROM federation_link_state WHERE from_uid=$1`, from.UID).Scan(&retired))
	require.Zero(t, retired)
	count(tx, 1)
	require.NoError(t, tx.Rollback())
	tx = begin()
	_, err = tx.ExecContext(ctx, `DELETE FROM events WHERE uid=$1`, event.UID)
	require.NoError(t, err)
	count(tx, 0)
	var remaining int
	require.NoError(t, tx.QueryRowContext(ctx, `SELECT count(*) FROM federation_link_state WHERE from_uid=$1`, from.UID).Scan(&remaining))
	require.Zero(t, remaining)
	require.NoError(t, tx.Rollback())
	tx = begin()
	_, err = tx.ExecContext(ctx, `DELETE FROM federation_link_operations WHERE event_uid=$1`, event.UID)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, `DELETE FROM federation_link_state WHERE from_uid=$1`, from.UID)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
	require.NoError(t, store.MaterializeFederatedProject(ctx, project.ID))
	tx = begin()
	count(tx, 1)
	var winner string
	require.NoError(t, tx.QueryRowContext(ctx, `SELECT event_uid FROM federation_link_state WHERE from_uid=$1 AND to_uid=$2 AND NOT pending_from AND NOT pending_to`, from.UID, to.UID).Scan(&winner))
	require.Equal(t, event.UID, winner)
	require.NoError(t, tx.Rollback())

	// Local unlink must retire the old winner in the same transaction.
	links, err := store.LinksByIssue(ctx, from.ID)
	require.NoError(t, err)
	require.Len(t, links, 1)
	_, err = store.DeleteLinkAndEvent(ctx, links[0], db.LinkEventParams{EventType: "issue.unlinked", EventIssueID: from.ID, FromUID: from.UID, ToUID: to.UID, Actor: "worker"})
	require.NoError(t, err)
	tx = begin()
	require.NoError(t, tx.QueryRowContext(ctx, `SELECT count(*) FROM federation_link_state WHERE event_uid=$1`, event.UID).Scan(&remaining))
	require.Zero(t, remaining)
	_, complete, err := db.IndexedFederationLinks(ctx, tx, []int64{project.ID}, db.FederationLinkScope{{FromUID: from.UID, ToUID: to.UID, Type: "blocks"}: {}})
	require.NoError(t, err)
	require.False(t, complete)
	require.NoError(t, tx.Rollback())
}
