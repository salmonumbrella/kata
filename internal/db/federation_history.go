package db

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

// HistoryEvent pairs a remote event with its hub cursor position.
type HistoryEvent struct {
	ID int64
	RemoteEvent
}

// HistoryStatus tracks backfill progress and the last failure for a project.
type HistoryStatus struct {
	State     string `json:"state"`
	Starts    string `json:"starts,omitempty"`
	AfterID   int64  `json:"after_id"`
	ThroughID int64  `json:"through_id"`
	LastError string `json:"last_error,omitempty"`
}

// ErrNotDirectSpoke indicates that the project lacks an enabled direct spoke binding.
var ErrNotDirectSpoke = errors.New("history backfill requires an enabled direct spoke")

// RequestFederationHistory queues a backfill without resetting existing progress.
func RequestFederationHistory(ctx context.Context, d *sql.DB, id int64) error {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var enabled bool
	if err := tx.QueryRowContext(ctx, `SELECT enabled FROM federation_bindings WHERE project_id=$1 AND role='spoke' AND relay_config IS NULL`, id).Scan(&enabled); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if !enabled {
		return ErrNotDirectSpoke
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO federation_history_backfills(project_id) VALUES($1) ON CONFLICT DO NOTHING`, id)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// FederationHistory returns the project’s backfill status.
func FederationHistory(ctx context.Context, d *sql.DB, id int64) (HistoryStatus, error) {
	var h HistoryStatus
	var requested bool
	err := d.QueryRowContext(ctx, `SELECT b.replay_horizon_event_id, h.project_id IS NOT NULL,COALESCE(h.after_id,0),COALESCE(h.last_error,'')
 FROM federation_bindings b LEFT JOIN federation_history_backfills h ON h.project_id=b.project_id WHERE b.project_id=$1`, id).Scan(&h.ThroughID, &requested, &h.AfterID, &h.LastError)
	h.ThroughID = max(0, h.ThroughID-1)
	switch {
	case h.AfterID >= h.ThroughID:
		h.State = "complete"
	case requested:
		h.State = "backfilling"
	default:
		h.State = "partial"
	}
	return h, err
}

// SaveFederationHistory advances only the page we polled. A reset or another
// worker winning the race invalidates both its rows and its error.
func SaveFederationHistory(ctx context.Context, d *sql.DB, postgres bool, b FederationBinding, after, next int64, page []HistoryEvent, msg string) error {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if next < after || next >= b.ReplayHorizonEventID {
		return errors.New("invalid history cursor")
	}
	// PostgreSQL must recheck the binding after waiting for a reset.
	lock := ""
	if postgres {
		lock = " FOR UPDATE"
	}
	res, err := tx.ExecContext(ctx, `UPDATE federation_history_backfills SET after_id=$1,last_error=$2 WHERE project_id=$3 AND after_id=$4 AND EXISTS(SELECT 1 FROM federation_bindings WHERE project_id=$3 AND replay_horizon_event_id=$5 AND hub_project_uid=$6 AND role='spoke' AND relay_config IS NULL AND enabled=1`+lock+`)`, next, msg, b.ProjectID, after, b.ReplayHorizonEventID, b.HubProjectUID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return errors.New("stale history page")
	}
	for _, e := range page {
		_, err = tx.ExecContext(ctx, `INSERT INTO federation_history_events(id,uid,origin_instance_uid,project_id,envelope_project_uid,project_name,issue_uid,related_issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash,created_at)
 VALUES($1,$2,$3,COALESCE((SELECT id FROM projects WHERE uid=$15 AND deleted_at IS NULL),$4),NULLIF($15,''),$5,$6,$7,$8,$9,$10,$11,$12,$13,$14) ON CONFLICT(uid) DO NOTHING`, e.ID, e.EventUID, e.OriginInstanceUID, b.ProjectID, e.ProjectName, e.IssueUID, e.RelatedIssueUID, e.Type, e.Actor, string(e.Payload), e.HLCPhysicalMS, e.HLCCounter, e.ContentHash, e.CreatedAt.UTC().Format(EventTimestampFormat), e.ProjectUID)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

const historyWindowProbe = `SELECT 1 FROM federation_history_events WHERE created_at >= $1 AND created_at <= $2`

// WindowQuery avoids merging and sorting two event streams when the
// requested window has no fetched history.
func WindowQuery(ctx context.Context, d *sql.DB, query string, p EventsInWindowParams) (string, error) {
	if !p.IncludeHistory {
		return query, nil
	}
	probe := historyWindowProbe
	args := []any{p.Since, p.Until}
	if p.ProjectID != 0 {
		probe += " AND project_id=$3"
		args = append(args, p.ProjectID)
	}
	var found bool
	if err := d.QueryRowContext(ctx, "SELECT EXISTS("+probe+")", args...).Scan(&found); err != nil {
		return "", err
	}
	if found {
		return HistoryQuery(query, true), nil
	}
	return query, nil
}

// HistoryQuery keeps the caller's authorization predicates and joins intact.
// Sort the two ID spaces separately, with live events last in ascending order.
func HistoryQuery(query string, includeLive bool) string {
	const old = `SELECT h.envelope_project_uid,h.id,h.uid,h.origin_instance_uid,h.project_id,h.project_name,
 (SELECT id FROM issues WHERE uid=h.issue_uid) AS issue_id,h.issue_uid,
 (SELECT id FROM issues WHERE uid=h.related_issue_uid) AS related_issue_id,h.related_issue_uid,
 h.type,h.actor,h.payload,h.hlc_physical_ms,h.hlc_counter,h.content_hash,h.created_at
 FROM federation_history_events h WHERE NOT EXISTS (SELECT 1 FROM events l WHERE l.uid=h.uid)`
	// The filing project controls access. The original UID belongs to the content hash.
	query = strings.ReplaceAll(query, "e.project_id, p.uid, e.project_name", "e.project_id, COALESCE(e.envelope_project_uid,p.uid), e.project_name")
	source := old
	if includeLive {
		source = `SELECT 1 AS live, NULL AS envelope_project_uid, l.* FROM events l UNION ALL SELECT 0 AS live, a.* FROM (` + old + `) a`
		query = strings.Replace(query, "ORDER BY e.id DESC", "ORDER BY e.live DESC, e.id DESC", 1)
		query = strings.Replace(query, "ORDER BY e.id ASC", "ORDER BY e.live ASC, e.id ASC", 1)
	}
	return strings.ReplaceAll(query, "FROM events e", "FROM ("+source+") e")
}

// FederationHistoryStart returns the date federation was last enabled or an empty string.
func FederationHistoryStart(ctx context.Context, d *sql.DB, id int64) (string, error) {
	var start string
	err := d.QueryRowContext(ctx, `SELECT substr(CAST(created_at AS TEXT),1,10) FROM events WHERE project_id=$1 AND type='project.federation_enabled' ORDER BY id DESC LIMIT 1`, id).Scan(&start)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return start, err
}

// FederationHistoryCount counts archived events involving the issue in either role.
func FederationHistoryCount(ctx context.Context, d *sql.DB, uid string) (int64, error) {
	var count int64
	err := d.QueryRowContext(ctx, `SELECT count(*) FROM federation_history_events WHERE issue_uid=$1 OR related_issue_uid=$1`, uid).Scan(&count)
	return count, err
}

// MoveFederationHistory returns the UID keys whose envelopes need rehashing.
func MoveFederationHistory(ctx context.Context, tx *sql.Tx, source, target Project) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `UPDATE federation_history_events SET project_id=$1,project_name=$2,envelope_project_uid=NULL WHERE project_id=$3 RETURNING uid`, target.ID, target.Name, source.ID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var keys []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, rows.Err()
}
