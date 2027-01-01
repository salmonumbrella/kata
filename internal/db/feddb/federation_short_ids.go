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
 WHERE i.project_id=$2 AND i.uid=$3 AND i.short_id<>$1`, id, projectID, uid).Scan(&holder)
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
