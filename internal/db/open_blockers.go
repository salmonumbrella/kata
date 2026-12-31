package db

import (
	"context"
	"database/sql"
	"fmt"
)

// OpenBlocker is the narrow relationship projection for an active blocker.
type OpenBlocker struct {
	LinkedIssue
	Title       string
	ProjectUID  string
	ProjectName string
}

// ActiveBlockerJoinSQL completes a FROM links l clause. The caller supplies
// the target constraint and the backend's endpoint authorization predicate.
const ActiveBlockerJoinSQL = `
 JOIN issues blocker ON blocker.id = l.from_issue_id
 JOIN projects bp ON bp.id = blocker.project_id
 WHERE l.type = 'blocks'
   AND blocker.status = 'open'
   AND blocker.deleted_at IS NULL
   AND bp.deleted_at IS NULL`

// ActiveBlockerLinksSQL also requires an open, live target.
const ActiveBlockerLinksSQL = `
 FROM links l
 JOIN issues blocked ON blocked.id = l.to_issue_id` + ActiveBlockerJoinSQL + `
   AND blocked.status = 'open'
   AND blocked.deleted_at IS NULL`

// ReadOpenBlockers shares the narrow projection between both stores.
// membersCTE and endpoints come from the backend's existing scope queries.
func ReadOpenBlockers(
	ctx context.Context,
	q interface {
		QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	},
	issueID int64,
	scope *APITokenScope,
	membersCTE string,
	endpoints func(context.Context, string, *[]any) string,
) ([]OpenBlocker, error) {
	query := `SELECT blocker.id, blocker.uid, blocker.project_id,
		blocker.short_id, blocker.status, blocker.title, bp.uid, bp.name` +
		ActiveBlockerLinksSQL

	var args []any
	if scope != nil {
		query = membersCTE + query + `
			AND blocked.id IN (SELECT id FROM scope_members)
			AND blocker.id IN (SELECT id FROM scope_members)`
		args = append(args, scope.RootIssueUID, scope.ProjectUID)
	}

	bind := func(value any) string {
		args = append(args, value)
		return fmt.Sprintf("$%d", len(args))
	}
	query += `
		AND l.to_issue_id = ` + bind(issueID) + `
		AND bp.uid <> ` + bind(SystemProjectUID) + `
		AND bp.name <> ` + bind(SystemProjectName) + `
		AND ` + endpoints(ctx, "l.", &args) + `
		ORDER BY blocker.id ASC`

	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []OpenBlocker
	for rows.Next() {
		var b OpenBlocker
		if err := rows.Scan(
			&b.ID, &b.UID, &b.ProjectID, &b.ShortID,
			&b.Status, &b.Title, &b.ProjectUID, &b.ProjectName,
		); err != nil {
			return nil, err
		}
		RecordExposedIssue(ctx, b.ID)
		out = append(out, b)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}
