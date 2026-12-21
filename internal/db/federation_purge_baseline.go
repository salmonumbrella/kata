package db

import (
	"context"
	"database/sql"
	"errors"
)

// PurgeBaselineStore supports deferred unsigned hub baselines. The durable
// work item points to an existing purge audit row and carries no authority.
type PurgeBaselineStore interface {
	PendingPurgeBaselines(context.Context) ([]int64, error)
	RefreshPendingPurgeBaseline(context.Context, int64) error
}

// PurgeBaselineMetadataPrefix keys local pending purge work by project UID.
const PurgeBaselineMetadataPrefix = "federation.purge_baseline."

type observedFederationResetKey struct{}

// WithObservedFederationReset limits a metadata refresh to a reset observed
// before entering the writer. Explicit refreshes without this option still
// force publication even when the current horizon covers every known reset.
func WithObservedFederationReset(ctx context.Context, cursor int64) context.Context {
	return context.WithValue(ctx, observedFederationResetKey{}, cursor)
}

// FederationResetCovered compares the request's observed reset with the
// binding read inside the publication transaction.
func FederationResetCovered(ctx context.Context, horizon int64) bool {
	cursor, ok := ctx.Value(observedFederationResetKey{}).(int64)
	return ok && cursor > 0 && horizon >= cursor
}

type deferredPurgeBaselineKey struct{}

// WithDeferredPurgeBaseline requests durable follow-up in the purge transaction.
func WithDeferredPurgeBaseline(ctx context.Context) context.Context {
	return context.WithValue(ctx, deferredPurgeBaselineKey{}, true)
}

// RecordPurgeBaseline supersedes older work even when this purge must refresh
// synchronously. An unsigned worker cannot take over a later signed request.
func RecordPurgeBaseline(ctx context.Context, tx Transaction, pl PurgeLog) error {
	if pl.ProjectUID == nil || pl.PurgeResetAfterEventID == nil {
		return nil
	}
	key := PurgeBaselineMetadataPrefix + *pl.ProjectUID
	deferred, _ := ctx.Value(deferredPurgeBaselineKey{}).(bool)
	if _, _, signed := RootAttributionFromContext(ctx); signed || !deferred {
		_, err := tx.ExecContext(ctx, "DELETE FROM meta WHERE key=$1", key)
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO meta(key,value)
		SELECT $1,$2 WHERE EXISTS (
			SELECT 1 FROM federation_bindings WHERE project_id=$3 AND enabled=1 AND role='hub'
		) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, pl.UID, pl.ProjectID)
	return err
}

// PendingPurgeBaselines also filters out work already covered by a metadata
// read that refreshed the horizon before the worker ran.
func PendingPurgeBaselines(ctx context.Context, pool *sql.DB) ([]int64, error) {
	rows, err := pool.QueryContext(ctx, `SELECT p.id FROM federation_bindings b
		JOIN projects p ON p.id=b.project_id
		JOIN meta m ON m.key=$1 || p.uid
		JOIN purge_log l ON l.uid=m.value AND l.project_id=p.id AND l.project_uid=p.uid
		WHERE p.deleted_at IS NULL AND b.enabled=1 AND b.role='hub'
		  AND l.purge_reset_after_event_id>b.replay_horizon_event_id ORDER BY p.id`, PurgeBaselineMetadataPrefix)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// TakePurgeBaseline consumes the current marker in the transaction publishing
// the baseline and both cursors. Rollback keeps the marker available for retry.
// The actor is an audit label only. Never attach it to a signing context.
func TakePurgeBaseline(ctx context.Context, tx Transaction, project Project, binding FederationBinding) (string, bool, error) {
	if _, _, signed := RootAttributionFromContext(ctx); signed {
		return "", false, nil
	}
	key := PurgeBaselineMetadataPrefix + project.UID
	var actor string
	err := tx.QueryRowContext(ctx, `SELECT l.actor FROM meta m JOIN purge_log l ON l.uid=m.value
		WHERE m.key=$1 AND l.project_id=$2 AND l.project_uid=$3
		  AND l.purge_reset_after_event_id>$4`, key, project.ID, project.UID, binding.ReplayHorizonEventID).Scan(&actor)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	_, err = tx.ExecContext(ctx, "DELETE FROM meta WHERE key=$1", key)
	return actor, err == nil, err
}
