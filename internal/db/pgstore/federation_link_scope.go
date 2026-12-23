package pgstore

import (
	"context"
	"database/sql"
	"errors"

	"go.kenn.io/kata/internal/db"
)

// reconcileFederatedLinkScope reconciles the links the scope covers from the
// history of its issues alone. Rows outside the scope are neither read nor
// written. The accepted events must already be stored.
func reconcileFederatedLinkScope(
	ctx context.Context,
	tx *sql.Tx,
	m *federatedMaterialization,
	scope *db.FederationLinkScope,
) error {
	if len(m.groupProjectIDs) == 0 || len(scope.Subjects()) == 0 {
		return nil
	}
	history := federationLinkHistory{tx: tx, group: m.groupProjectIDs}
	events, err := db.ScopedFederationLinkEvents(ctx, scope, history)
	if err != nil {
		return err
	}
	events, err = filterRelayCrossProjectLinkEvents(ctx, tx, m.groupProjectIDs, events)
	if err != nil {
		return err
	}
	projection := db.FoldEvents(events)
	scope.RestrictLinks(&projection)
	var endpoints []string
	for _, edge := range projection.PresentLinks() {
		endpoints = append(endpoints, edge.Key.FromUID, edge.Key.ToUID)
	}
	issueIDs, err := history.issueIDs(ctx, endpoints)
	if err != nil {
		return err
	}
	existing, err := history.linkRows(ctx, scope)
	if err != nil {
		return err
	}
	var reparented []string
	for _, edge := range projection.PresentLinks() {
		_, child := issueIDs[edge.Key.FromUID]
		_, parent := issueIDs[edge.Key.ToUID]
		if _, stored := existing[edge.Key]; edge.Key.Type == "parent" && child && parent && !stored {
			reparented = append(reparented, edge.Key.FromUID)
		}
	}
	if err := reconcileFederatedLinkRows(ctx, tx, m, projection, issueIDs, existing); err != nil {
		return err
	}
	return db.ValidateFederatedParentChains(ctx, history, reparented)
}

// federationLinkHistory reads one binding group's link history and link rows
// by issue.
type federationLinkHistory struct {
	tx    *sql.Tx
	group []int64
}

const federationLinkEventColumns = `e.uid, e.origin_instance_uid, p.uid, e.issue_uid, e.related_issue_uid,
       e.type, e.actor, e.payload, e.hlc_physical_ms, e.hlc_counter, e.created_at`

func (h federationLinkHistory) SubjectEvents(ctx context.Context, issueUIDs []string) ([]db.FoldEvent, error) {
	return h.events(ctx, issueUIDs, db.FederationLinkAffectingEventTypes(), true)
}

func (h federationLinkHistory) IdentityEvents(ctx context.Context, issueUIDs []string) ([]db.FoldEvent, error) {
	return h.events(ctx, issueUIDs, []string{"issue.created", "issue.snapshot", "issue.moved"}, false)
}

// events returns the events of the given types filed under the issues and,
// with named, the events naming them, as far as the group's full link read
// returns them: an event outside the group joins through a retained move or a
// recorded snapshot relocation of its issue, as in
// federationFoldEventsForProjectsQuery.
func (h federationLinkHistory) events(ctx context.Context, issueUIDs, eventTypes []string, named bool) ([]db.FoldEvent, error) {
	peers := ""
	if named {
		peers = `
  UNION
  SELECT r.event_id FROM event_link_peers r WHERE r.issue_uid = ANY($2::text[])`
	}
	rows, err := h.tx.QueryContext(ctx, `WITH picked AS MATERIALIZED (
  SELECT e.id FROM events e WHERE e.issue_uid = ANY($2::text[]) AND e.type = ANY($3::text[])`+peers+`
),
in_history AS MATERIALIZED (
  SELECT DISTINCT e.issue_uid AS uid FROM picked k JOIN events e ON e.id = k.id
  WHERE e.issue_uid IS NOT NULL
    AND (EXISTS(SELECT 1 FROM issues i WHERE i.uid = e.issue_uid AND i.project_id = ANY($1::bigint[]))
      OR EXISTS(SELECT 1 FROM events h WHERE h.issue_uid = e.issue_uid AND h.project_id = ANY($1::bigint[])))
),
moved_uids AS MATERIALIZED (
  SELECT h.uid FROM in_history h
  WHERE EXISTS(SELECT 1 FROM events m WHERE m.issue_uid = h.uid AND m.type = 'issue.moved')
),
reloc_resets AS MATERIALIZED (
  SELECT reset.issue_uid, reset.project_id AS reset_project_id, m.project_id AS snap_project_id,
         m.hlc_physical_ms, m.hlc_counter, m.origin_instance_uid, m.uid AS move_uid
  FROM in_history h
  JOIN events reset ON reset.issue_uid = h.uid AND reset.type = 'sync.reset_required'
  JOIN events m ON m.uid = reset.payload::jsonb->>'move_event_uid' AND m.type = 'issue.snapshot'
  WHERE NOT EXISTS(SELECT 1 FROM moved_uids mu WHERE mu.uid = h.uid)
)
SELECT `+federationLinkEventColumns+`
FROM picked k
JOIN events e ON e.id = k.id
JOIN projects p ON p.id = e.project_id
WHERE e.type = ANY($3::text[])
  AND (e.project_id = ANY($1::bigint[])
    OR EXISTS(SELECT 1 FROM moved_uids mu WHERE mu.uid = e.issue_uid)
    OR (EXISTS(SELECT 1 FROM reloc_resets rr WHERE rr.issue_uid = e.issue_uid AND (rr.snap_project_id = e.project_id OR rr.reset_project_id = e.project_id))
      AND NOT (e.type = 'issue.snapshot' AND EXISTS(SELECT 1 FROM reloc_resets rr
        WHERE rr.issue_uid = e.issue_uid AND rr.reset_project_id = e.project_id
          AND (e.hlc_physical_ms, e.hlc_counter, e.origin_instance_uid COLLATE "C", e.uid COLLATE "C")
            > (rr.hlc_physical_ms, rr.hlc_counter, rr.origin_instance_uid COLLATE "C", rr.move_uid COLLATE "C")
          AND NOT EXISTS(SELECT 1 FROM reloc_resets back
            WHERE back.issue_uid = e.issue_uid AND back.snap_project_id = e.project_id
              AND (back.hlc_physical_ms, back.hlc_counter, back.origin_instance_uid COLLATE "C", back.move_uid COLLATE "C")
                > (rr.hlc_physical_ms, rr.hlc_counter, rr.origin_instance_uid COLLATE "C", rr.move_uid COLLATE "C")
              AND (back.hlc_physical_ms, back.hlc_counter, back.origin_instance_uid COLLATE "C", back.move_uid COLLATE "C")
                <= (e.hlc_physical_ms, e.hlc_counter, e.origin_instance_uid COLLATE "C", e.uid COLLATE "C"))))))`,
		h.group, issueUIDs, eventTypes)
	if err != nil {
		return nil, mapSQLError(err, nil)
	}
	return scanFederationFoldEventsWithoutBaseline(rows)
}

func (h federationLinkHistory) AuthorRewrites(ctx context.Context) ([]db.FoldEvent, error) {
	rows, err := h.tx.QueryContext(ctx, `SELECT `+federationLinkEventColumns+`
FROM events e JOIN projects p ON p.id = e.project_id
WHERE e.project_id = ANY($1::bigint[]) AND e.type LIKE 'project.%' AND e.type = 'project.author_rewritten'`, h.group)
	if err != nil {
		return nil, mapSQLError(err, nil)
	}
	return scanFederationFoldEventsWithoutBaseline(rows)
}

// issueIDs resolves the issues that have a row in the group.
func (h federationLinkHistory) issueIDs(ctx context.Context, issueUIDs []string) (map[string]int64, error) {
	rows, err := h.tx.QueryContext(ctx, `SELECT uid, id FROM issues
WHERE uid = ANY($2::text[]) AND project_id = ANY($1::bigint[])`, h.group, issueUIDs)
	if err != nil {
		return nil, mapSQLError(err, nil)
	}
	defer func() { _ = rows.Close() }()
	ids := map[string]int64{}
	for rows.Next() {
		var uid string
		var id int64
		if err := rows.Scan(&uid, &id); err != nil {
			return nil, mapSQLError(err, nil)
		}
		ids[uid] = id
	}
	return ids, mapSQLError(rows.Err(), nil)
}

// linkRows returns the group's stored links that the scope covers.
func (h federationLinkHistory) linkRows(ctx context.Context, scope *db.FederationLinkScope) (map[db.FoldLinkKey]federatedLinkRow, error) {
	rows, err := h.tx.QueryContext(ctx, `WITH picked AS (
  SELECT id FROM links WHERE from_issue_uid = ANY($2::text[])
  UNION
  SELECT id FROM links WHERE to_issue_uid = ANY($2::text[])
)
SELECT l.id, l.from_issue_id, l.to_issue_id, l.from_issue_uid, l.to_issue_uid, l.type, l.author, l.created_at
FROM picked k JOIN links l ON l.id = k.id
JOIN issues f ON f.id = l.from_issue_id JOIN issues t ON t.id = l.to_issue_id
WHERE f.project_id = ANY($1::bigint[]) AND t.project_id = ANY($1::bigint[])`, h.group, scope.Subjects())
	if err != nil {
		return nil, mapSQLError(err, nil)
	}
	defer func() { _ = rows.Close() }()
	output := map[db.FoldLinkKey]federatedLinkRow{}
	for rows.Next() {
		var row federatedLinkRow
		if err := rows.Scan(&row.id, &row.fromID, &row.toID, &row.fromUID, &row.toUID,
			&row.typ, &row.author, &row.createdAt); err != nil {
			return nil, mapSQLError(err, nil)
		}
		if scope.Covers(row.key()) {
			output[row.key()] = row
		}
	}
	return output, mapSQLError(rows.Err(), nil)
}

const federationGroupParentLinks = ` FROM links l
JOIN issues f ON f.id = l.from_issue_id JOIN issues t ON t.id = l.to_issue_id
WHERE l.type = 'parent' AND f.project_id = ANY($1::bigint[]) AND t.project_id = ANY($1::bigint[])`

func (h federationLinkHistory) Parent(ctx context.Context, childUID string) (string, bool, error) {
	var parent string
	err := h.tx.QueryRowContext(ctx, `SELECT l.to_issue_uid`+federationGroupParentLinks+` AND l.from_issue_uid = $2`, h.group, childUID).Scan(&parent)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return parent, err == nil, mapSQLError(err, nil)
}

func (h federationLinkHistory) Children(ctx context.Context, parentUIDs []string) ([]string, error) {
	rows, err := h.tx.QueryContext(ctx, `SELECT l.from_issue_uid`+federationGroupParentLinks+` AND l.to_issue_uid = ANY($2::text[])`, h.group, parentUIDs)
	if err != nil {
		return nil, mapSQLError(err, nil)
	}
	defer func() { _ = rows.Close() }()
	var children []string
	for rows.Next() {
		var child string
		if err := rows.Scan(&child); err != nil {
			return nil, mapSQLError(err, nil)
		}
		children = append(children, child)
	}
	return children, mapSQLError(rows.Err(), nil)
}
