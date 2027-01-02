package feddb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/shortid"
)

// ReconcileHubShortIDHistory repairs a binding that synced before hub short IDs
// were applied: its cursor is past the clashing events. It succeeds once per
// binding, and skips the replay when no longer ID shows a past clash.
func ReconcileHubShortIDHistory(ctx context.Context, q db.Transaction, b db.FederationBinding, replay func() error) error {
	key := fmt.Sprintf("%s%d", db.FederationShortIDsPrefix, b.ProjectID)
	value := fmt.Sprintf("%s/%d", b.HubProjectUID, b.CreatedAt.UnixNano())
	var done bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM meta WHERE key=$1 AND value=$2)`, key, value).Scan(&done); err != nil || done {
		return err
	}
	var extended bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM issues WHERE project_id=$1 AND length(short_id)>$2)`,
		b.ProjectID, shortid.MinLength).Scan(&extended); err != nil {
		return err
	}
	if extended {
		if err := replay(); err != nil {
			return err
		}
	}
	_, err := q.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES($1,$2) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value)
	return err
}

// ApplyHubShortIDs rechecks project membership and assignments inside the
// materialization transaction. A displaced issue may arrive on a later page.
func ApplyHubShortIDs(ctx context.Context, tx *sql.Tx, projectID int64, ids map[string]string,
	assign func(db.FoldIssue) (string, error), insertReset func(db.Project) (int64, error),
) error {
	set := func(uid, id string) error {
		_, err := tx.ExecContext(ctx, `UPDATE issues SET short_id=$1, revision=revision+1
 WHERE project_id=$2 AND uid=$3`, id, projectID, uid)
		return err
	}
	changed := false
	for _, uid := range slices.Sorted(maps.Keys(ids)) {
		id := ids[uid]
		var holder sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT other.uid FROM issues i
 LEFT JOIN issues other ON other.project_id=i.project_id AND other.short_id=$1
 WHERE i.project_id=$2 AND i.uid=$3 AND i.short_id<>$1
 AND NOT EXISTS (SELECT 1 FROM purge_log WHERE project_id=i.project_id AND short_id=$1)`, id, projectID, uid).Scan(&holder)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if expected, err := shortid.Derive(uid, len(id)); err != nil || expected != id {
			return fmt.Errorf("hub short_id %q does not match uid %q", id, uid)
		}
		if holder.Valid {
			// Start beyond the occupied suffix: the allocator may otherwise
			// reuse the holder's current ID.
			longer, err := shortid.Derive(holder.String, len(id)+1)
			if err != nil {
				return err
			}
			free, err := assign(db.FoldIssue{UID: holder.String, ShortID: longer})
			if err != nil {
				return err
			}
			if err := set(holder.String, free); err != nil {
				return err
			}
		}
		if err := set(uid, id); err != nil {
			return err
		}
		changed = true
	}
	if !changed {
		return nil
	}
	project := db.Project{ID: projectID}
	if err := tx.QueryRowContext(ctx, `SELECT uid, name FROM projects WHERE id=$1`, projectID).Scan(&project.UID, &project.Name); err != nil {
		return err
	}
	cursor, err := insertReset(project)
	if err != nil {
		return err
	}
	return RecordFederationProjectUIReset(ctx, tx, project, cursor)
}
