package dbtest

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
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
	tx := begin()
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
		var missing bool
		require.NoError(t, tx.QueryRowContext(ctx, `SELECT pending_to FROM federation_link_state WHERE from_uid=$1 AND to_uid=$2`, from.UID, to.UID).Scan(&missing))
		require.Equal(t, i < 2, missing)
		if i == 0 {
			require.NoError(t, tx.Rollback())
		} else {
			require.NoError(t, tx.Commit())
		}
	}
	tx = begin()
	_, err = tx.ExecContext(ctx, `UPDATE federation_link_operations SET operations='[]' WHERE event_uid=$1`, event.UID)
	require.NoError(t, err)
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
}
