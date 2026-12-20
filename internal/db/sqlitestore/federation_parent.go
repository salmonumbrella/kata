package sqlitestore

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
	groups, scope := encodeFederationProjectIDArray(projectIDs), encodeFederationUIDArray(children)
	var unsafe bool
	err := tx.QueryRowContext(ctx, `
WITH children(uid) AS MATERIALIZED (SELECT value FROM json_each(?2))
SELECT EXISTS(
        SELECT 1 FROM (
            SELECT issue_uid FROM events WHERE type='issue.moved' AND issue_uid IS NOT NULL
            UNION ALL
            SELECT issue_uid FROM events WHERE type='sync.reset_required' AND issue_uid IS NOT NULL
        ) m
        WHERE EXISTS(SELECT 1 FROM issues i WHERE i.uid=m.issue_uid AND i.project_id IN (SELECT value FROM json_each(?1)))
           OR EXISTS(SELECT 1 FROM events h WHERE h.issue_uid=m.issue_uid AND h.project_id IN (SELECT value FROM json_each(?1))))
    OR EXISTS(
        SELECT 1 FROM events e WHERE e.project_id IN (SELECT value FROM json_each(?1))
        AND (e.type='project.author_rewritten' OR
            ((e.issue_uid IN (SELECT uid FROM children) OR e.related_issue_uid IN (SELECT uid FROM children)) IS NOT TRUE
             AND (e.type IN ('issue.linked','issue.unlinked','issue.links_changed')
                  OR (e.type IN ('issue.created','issue.snapshot')
                      AND (instr(e.payload,'"links"')>0 OR instr(e.payload,'\u')>0))))))`, groups, scope).Scan(&unsafe)
	if err != nil || unsafe {
		return nil, false, err
	}
	rows, err := tx.QueryContext(ctx, `
WITH children(uid) AS MATERIALIZED (SELECT value FROM json_each(?2))
SELECT e.uid,e.origin_instance_uid,p.uid,e.issue_uid,e.related_issue_uid,
       e.type,e.actor,e.payload,e.hlc_physical_ms,e.hlc_counter,e.created_at
FROM events e JOIN projects p ON p.id=e.project_id
WHERE e.project_id IN (SELECT value FROM json_each(?1))
  AND (e.issue_uid IN (SELECT uid FROM children) OR e.related_issue_uid IN (SELECT uid FROM children))
  AND e.type IN (SELECT value FROM json_each(?3))
ORDER BY e.id`, groups, scope, encodeFederationUIDArray(db.FederationLinkAffectingEventTypes()))
	if err != nil {
		return nil, false, err
	}
	events, err := scanFederationFoldEvents(rows)
	return events, err == nil, err
}
