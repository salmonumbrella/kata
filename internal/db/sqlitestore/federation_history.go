package sqlitestore

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"go.kenn.io/kata/internal/db"
)

// FederationHistoryTransfer reads a local transfer checkpoint.
func (d *Store) FederationHistoryTransfer(ctx context.Context, projectUID, issueUID string) (db.FederationHistoryTransfer, error) {
	var out db.FederationHistoryTransfer
	var started, updated string
	err := d.QueryRowContext(ctx, `SELECT project_uid,issue_uid,horizon_event_id,acknowledged_through_event_id,hub_reset_after_event_id,complete,started_at,updated_at FROM federation_history_transfers WHERE project_uid=? AND issue_uid=?`, projectUID, issueUID).
		Scan(&out.ProjectUID, &out.IssueUID, &out.HorizonEventID, &out.AcknowledgedThroughEventID, &out.HubResetAfterEventID, &out.Complete, &started, &updated)
	if err != nil {
		if err == sql.ErrNoRows {
			return out, db.ErrNotFound
		}
		return out, fmt.Errorf("read federation history transfer: %w", err)
	}
	out.StartedAt, err = time.Parse(time.RFC3339Nano, started)
	if err != nil {
		return out, err
	}
	out.UpdatedAt, err = time.Parse(time.RFC3339Nano, updated)
	return out, err
}

// PutFederationHistoryPage atomically stores a history page and checkpoint.
func (d *Store) PutFederationHistoryPage(ctx context.Context, page db.FederationHistoryPage) error {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	t := page.Transfer
	for _, event := range page.Events {
		if event.ProjectUID != t.ProjectUID || event.IssueUID != t.IssueUID {
			return fmt.Errorf("federation history event identity does not match transfer")
		}
	}
	if t.StartedAt.IsZero() {
		t.StartedAt = time.Now().UTC()
	}
	if t.UpdatedAt.IsZero() {
		t.UpdatedAt = time.Now().UTC()
	}
	var oldHorizon, oldAck int64
	var oldComplete bool
	err = tx.QueryRowContext(ctx, `SELECT horizon_event_id,acknowledged_through_event_id,complete FROM federation_history_transfers WHERE project_uid=? AND issue_uid=?`, t.ProjectUID, t.IssueUID).Scan(&oldHorizon, &oldAck, &oldComplete)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	if err == nil && (oldHorizon != t.HorizonEventID || t.AcknowledgedThroughEventID < oldAck || oldComplete && !t.Complete) {
		return fmt.Errorf("%w: federation history checkpoint regressed", db.ErrRemoteEventConflict)
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO federation_history_transfers(project_uid,issue_uid,horizon_event_id,acknowledged_through_event_id,hub_reset_after_event_id,complete,started_at,updated_at) VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(project_uid,issue_uid) DO UPDATE SET acknowledged_through_event_id=excluded.acknowledged_through_event_id,hub_reset_after_event_id=excluded.hub_reset_after_event_id,complete=excluded.complete,updated_at=excluded.updated_at`, t.ProjectUID, t.IssueUID, t.HorizonEventID, t.AcknowledgedThroughEventID, t.HubResetAfterEventID, t.Complete, t.StartedAt.UTC().Format(time.RFC3339Nano), t.UpdatedAt.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return fmt.Errorf("write federation history transfer: %w", err)
	}
	for _, event := range page.Events {
		var existingHash string
		err = tx.QueryRowContext(ctx, `SELECT content_hash FROM federation_history_events WHERE project_uid=? AND event_uid=?`, event.ProjectUID, event.EventUID).Scan(&existingHash)
		if err == nil {
			if existingHash != event.ContentHash {
				return fmt.Errorf("%w: federation history event %s", db.ErrRemoteEventConflict, event.EventUID)
			}
			continue
		}
		if err != sql.ErrNoRows {
			return err
		}
		var liveHash string
		err = tx.QueryRowContext(ctx, `SELECT content_hash FROM events WHERE uid=?`, event.EventUID).Scan(&liveHash)
		if err == nil {
			if liveHash != event.ContentHash {
				return fmt.Errorf("%w: federation event %s", db.ErrRemoteEventConflict, event.EventUID)
			}
		}
		if err != sql.ErrNoRows {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO federation_history_events(project_uid,issue_uid,event_uid,hub_event_id,content_hash,envelope) VALUES(?,?,?,?,?,?)`, event.ProjectUID, event.IssueUID, event.EventUID, event.HubEventID, event.ContentHash, string(event.Envelope))
		if err != nil {
			return fmt.Errorf("insert federation history event: %w", err)
		}
	}
	return tx.Commit()
}

// FederationHistoryEvents reads retained events after a hub cursor.
func (d *Store) FederationHistoryEvents(ctx context.Context, projectUID, issueUID string, afterHubEventID int64, limit int) ([]db.FederationHistoryEvent, error) {
	if limit <= 0 || limit > 1000 {
		return nil, fmt.Errorf("invalid federation history page limit")
	}
	rows, err := d.QueryContext(ctx, `SELECT project_uid,issue_uid,event_uid,hub_event_id,content_hash,envelope FROM federation_history_events WHERE project_uid=? AND issue_uid=? AND hub_event_id>? ORDER BY hub_event_id LIMIT ?`, projectUID, issueUID, afterHubEventID, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []db.FederationHistoryEvent
	for rows.Next() {
		var e db.FederationHistoryEvent
		var envelope string
		if err := rows.Scan(&e.ProjectUID, &e.IssueUID, &e.EventUID, &e.HubEventID, &e.ContentHash, &envelope); err != nil {
			return nil, err
		}
		e.Envelope = []byte(envelope)
		out = append(out, e)
	}
	return out, rows.Err()
}

// ClearFederationHistory deletes one local issue transfer.
func (d *Store) ClearFederationHistory(ctx context.Context, projectUID, issueUID string) (int64, error) {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	r, err := tx.ExecContext(ctx, `DELETE FROM federation_history_events WHERE project_uid=? AND issue_uid=?`, projectUID, issueUID)
	if err != nil {
		return 0, err
	}
	n, err := r.RowsAffected()
	if err != nil {
		return 0, err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM federation_history_transfers WHERE project_uid=? AND issue_uid=?`, projectUID, issueUID); err != nil {
		return 0, err
	}
	return n, tx.Commit()
}
