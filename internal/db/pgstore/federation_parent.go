package pgstore

import (
	"context"
	"database/sql"

	"go.kenn.io/kata/internal/db"
)

// Local issue creation can resolve pending links between pushes. Never rely
// on stored links to represent omitted history. Require both header columns
// together to cover every potential link operation, including documents with
// escaped field names. Moves can bring in external history and author rewrites
// need the complete issue ownership history.
func federationParentHistory(ctx context.Context, tx *sql.Tx, projectIDs []int64, children []string) ([]db.FoldEvent, bool, error) {
	var unsafe bool
	err := tx.QueryRowContext(ctx, `
SELECT EXISTS(
        SELECT 1 FROM (
            SELECT issue_uid FROM events WHERE type='issue.moved' AND issue_uid IS NOT NULL
            UNION ALL
            SELECT issue_uid FROM events WHERE type='sync.reset_required' AND issue_uid IS NOT NULL
        ) m
        WHERE EXISTS(SELECT 1 FROM issues i WHERE i.uid=m.issue_uid AND i.project_id =ANY($1::bigint[]))
           OR EXISTS(SELECT 1 FROM events h WHERE h.issue_uid=m.issue_uid AND h.project_id =ANY($1::bigint[])))
    OR EXISTS(
        SELECT 1 FROM events e WHERE e.project_id=ANY($1::bigint[])
        AND (e.type='project.author_rewritten' OR
            ((e.issue_uid=ANY($2::text[]) OR e.related_issue_uid=ANY($2::text[])) IS NOT TRUE
             AND (e.type IN ('issue.linked','issue.unlinked','issue.links_changed')
                  OR (e.type IN ('issue.created','issue.snapshot')
                      AND (strpos(e.payload,'"links"')>0 OR strpos(e.payload,chr(92)||'u')>0))))))`, projectIDs, children).Scan(&unsafe)
	if err != nil || unsafe {
		return nil, false, mapSQLError(err, nil)
	}
	rows, err := tx.QueryContext(ctx, `
SELECT e.uid,e.origin_instance_uid,p.uid,e.issue_uid,e.related_issue_uid,
       e.type,e.actor,e.payload,e.hlc_physical_ms,e.hlc_counter,e.created_at
FROM events e JOIN projects p ON p.id=e.project_id
WHERE e.project_id=ANY($1::bigint[])
  AND (e.issue_uid=ANY($2::text[]) OR e.related_issue_uid=ANY($2::text[]))
  AND e.type=ANY($3::text[])
ORDER BY e.id`, projectIDs, children, db.FederationLinkAffectingEventTypes())
	if err != nil {
		return nil, false, mapSQLError(err, nil)
	}
	events, err := scanFederationFoldEvents(rows)
	return events, err == nil, err
}

// The scoped projection already fetched the accepted batch. Fall back if
// any accepted UID was absent (for example, after a relocation).
func acceptedParentScope(events []db.FoldEvent, accepted []string) []string {
	if len(accepted) == 0 {
		return nil
	}
	pending := make(map[string]bool, len(accepted))
	for _, uid := range accepted {
		pending[uid] = true
	}
	fresh := make([]db.FoldEvent, 0, len(accepted))
	for _, event := range events {
		if pending[event.UID] {
			fresh = append(fresh, event)
			delete(pending, event.UID)
		}
	}
	if len(pending) > 0 {
		return nil
	}
	return db.FederationParentScope(fresh)
}
