package sqlitestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"go.kenn.io/kata/internal/db"
)

// reconcileFederatedLinkScope reconciles the links the scope covers from the
// history of its issues alone. Rows outside the scope are neither read nor
// written. The accepted events must already be stored.
func reconcileFederatedLinkScope(
	ctx context.Context,
	tx *sql.Tx,
	binding db.FederationBinding,
	scope *db.FederationLinkScope,
	bumped map[int64]struct{},
) error {
	group, err := federationBindingGroupProjectIDs(ctx, tx, binding)
	if err != nil {
		return err
	}
	if len(group) == 0 || len(scope.Subjects()) == 0 {
		return nil
	}
	history := federationLinkHistory{tx: tx, group: encodeFederationProjectIDArray(group)}
	events, err := db.ScopedFederationLinkEvents(ctx, scope, history)
	if err != nil {
		return err
	}
	events, _, err = filterRelayCrossProjectLinkEvents(ctx, tx, group, events, false)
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
	if err := reconcileFederatedLinkRows(ctx, tx, projection, issueIDs, existing, bumped); err != nil {
		return err
	}
	return db.ValidateFederatedParentChains(ctx, history, reparented)
}

// federationLinkHistory reads one binding group's link history and link rows
// by issue. group is the JSON array of the group's project IDs.
type federationLinkHistory struct {
	tx    *sql.Tx
	group string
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
	types := " IN ('" + strings.Join(eventTypes, "','") + "')"
	peers := ""
	if named {
		peers = `
       UNION
       SELECT r.event_id FROM subjects s CROSS JOIN event_link_peers r ON r.issue_uid = s.uid`
	}
	//nolint:gosec // G202: only fixed SQL and registered event type literals are concatenated; values are bound.
	rows, err := h.tx.QueryContext(ctx, `
WITH target_projects(id) AS MATERIALIZED (
       SELECT DISTINCT CAST(value AS INTEGER) FROM json_each(?1)
     ),
     subjects(uid) AS MATERIALIZED (SELECT DISTINCT value FROM json_each(?2)),
     picked(id) AS MATERIALIZED (
       SELECT e.id FROM subjects s CROSS JOIN events e ON e.issue_uid = s.uid WHERE e.type`+types+peers+`
     ),
     in_history(uid) AS MATERIALIZED (
       SELECT DISTINCT e.issue_uid FROM picked k CROSS JOIN events e ON e.id = k.id
        WHERE e.issue_uid IS NOT NULL
          AND (EXISTS(SELECT 1 FROM issues i WHERE i.uid = e.issue_uid AND i.project_id IN (SELECT id FROM target_projects))
            OR EXISTS(SELECT 1 FROM events h WHERE h.issue_uid = e.issue_uid AND h.project_id IN (SELECT id FROM target_projects)))
     ),
     moved_uids(uid) AS MATERIALIZED (
       SELECT h.uid FROM in_history h
        WHERE EXISTS(SELECT 1 FROM events m WHERE m.issue_uid = h.uid AND m.type = 'issue.moved')
     ),
     reloc_resets(issue_uid, reset_project_id, move_project_id, m_ms, m_cnt, m_orig, m_uid) AS MATERIALIZED (
       SELECT reset.issue_uid, reset.project_id, m.project_id,
              m.hlc_physical_ms, m.hlc_counter, m.origin_instance_uid, m.uid
         FROM in_history h
         CROSS JOIN events reset ON reset.issue_uid = h.uid AND reset.type = 'sync.reset_required'
         JOIN events m ON m.uid = json_extract(reset.payload,'$.move_event_uid') AND m.type = 'issue.snapshot'
        WHERE h.uid NOT IN (SELECT uid FROM moved_uids)
     )
SELECT `+federationLinkEventColumns+`
  FROM picked k
  CROSS JOIN events e ON e.id = k.id
  JOIN projects p ON p.id = e.project_id
 WHERE e.type`+types+`
   AND (e.project_id IN (SELECT id FROM target_projects)
     OR e.issue_uid IN (SELECT uid FROM moved_uids)
     OR (EXISTS(SELECT 1 FROM reloc_resets r WHERE r.issue_uid = e.issue_uid AND (r.move_project_id = e.project_id OR r.reset_project_id = e.project_id))
         AND NOT (e.type = 'issue.snapshot' AND EXISTS(SELECT 1 FROM reloc_resets r
           WHERE r.issue_uid = e.issue_uid AND r.reset_project_id = e.project_id
             AND (e.hlc_physical_ms, e.hlc_counter, e.origin_instance_uid, e.uid) > (r.m_ms, r.m_cnt, r.m_orig, r.m_uid)
             AND NOT EXISTS(SELECT 1 FROM reloc_resets back
               WHERE back.issue_uid = e.issue_uid AND back.move_project_id = e.project_id
                 AND (back.m_ms, back.m_cnt, back.m_orig, back.m_uid) > (r.m_ms, r.m_cnt, r.m_orig, r.m_uid)
                 AND (back.m_ms, back.m_cnt, back.m_orig, back.m_uid) <= (e.hlc_physical_ms, e.hlc_counter, e.origin_instance_uid, e.uid))))))`,
		h.group, encodeFederationUIDArray(issueUIDs))
	if err != nil {
		return nil, fmt.Errorf("list scoped link events: %w", err)
	}
	return scanFederationFoldEventsWithBaseline(rows, false)
}

func (h federationLinkHistory) AuthorRewrites(ctx context.Context) ([]db.FoldEvent, error) {
	rows, err := h.tx.QueryContext(ctx, `
SELECT `+federationLinkEventColumns+`
  FROM json_each(?1) g
  CROSS JOIN events e INDEXED BY idx_events_project_level ON e.project_id = g.value AND e.type LIKE 'project.%' AND e.type = 'project.author_rewritten'
  JOIN projects p ON p.id = e.project_id`, h.group)
	if err != nil {
		return nil, fmt.Errorf("list author rewrites: %w", err)
	}
	return scanFederationFoldEventsWithBaseline(rows, false)
}

// issueIDs resolves the issues that have a row in the group.
func (h federationLinkHistory) issueIDs(ctx context.Context, issueUIDs []string) (map[string]int64, error) {
	rows, err := h.tx.QueryContext(ctx, `
SELECT i.uid, i.id
  FROM json_each(?2) u
  CROSS JOIN issues i ON i.uid = u.value
 WHERE i.project_id IN (SELECT value FROM json_each(?1))`, h.group, encodeFederationUIDArray(issueUIDs))
	if err != nil {
		return nil, fmt.Errorf("resolve scoped link endpoints: %w", err)
	}
	defer func() { _ = rows.Close() }()
	ids := map[string]int64{}
	for rows.Next() {
		var uid string
		var id int64
		if err := rows.Scan(&uid, &id); err != nil {
			return nil, fmt.Errorf("scan scoped link endpoint: %w", err)
		}
		ids[uid] = id
	}
	return ids, rows.Err()
}

// linkRows returns the group's stored links that the scope covers.
func (h federationLinkHistory) linkRows(ctx context.Context, scope *db.FederationLinkScope) (map[db.FoldLinkKey]federatedLinkRow, error) {
	rows, err := h.tx.QueryContext(ctx, `
WITH subjects(uid) AS MATERIALIZED (SELECT DISTINCT value FROM json_each(?2)),
     picked(id) AS (
       SELECT l.id FROM subjects s CROSS JOIN links l ON l.from_issue_uid = s.uid
       UNION
       SELECT l.id FROM subjects s CROSS JOIN links l ON l.to_issue_uid = s.uid
     )
SELECT l.id, l.from_issue_id, l.to_issue_id, l.from_issue_uid, l.to_issue_uid, l.type, l.author, CAST(l.created_at AS TEXT)
  FROM picked k
  CROSS JOIN links l ON l.id = k.id
  JOIN issues f ON f.id = l.from_issue_id
  JOIN issues t ON t.id = l.to_issue_id
 WHERE f.project_id IN (SELECT value FROM json_each(?1))
   AND t.project_id IN (SELECT value FROM json_each(?1))`, h.group, encodeFederationUIDArray(scope.Subjects()))
	if err != nil {
		return nil, fmt.Errorf("list scoped federated links: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[db.FoldLinkKey]federatedLinkRow{}
	for rows.Next() {
		var row federatedLinkRow
		if err := rows.Scan(&row.id, &row.fromID, &row.toID, &row.fromUID, &row.toUID, &row.typ, &row.author, &row.createdAt); err != nil {
			return nil, fmt.Errorf("scan scoped federated link: %w", err)
		}
		if scope.Covers(row.key()) {
			out[row.key()] = row
		}
	}
	return out, rows.Err()
}

const federationGroupParentLinks = `
  FROM links l
  JOIN issues f ON f.id = l.from_issue_id
  JOIN issues t ON t.id = l.to_issue_id
 WHERE l.type = 'parent'
   AND f.project_id IN (SELECT value FROM json_each(?1))
   AND t.project_id IN (SELECT value FROM json_each(?1))`

func (h federationLinkHistory) Parent(ctx context.Context, childUID string) (string, bool, error) {
	var parent string
	err := h.tx.QueryRowContext(ctx, `SELECT l.to_issue_uid`+federationGroupParentLinks+` AND l.from_issue_uid = ?2`, h.group, childUID).Scan(&parent)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read federated parent of %s: %w", childUID, err)
	}
	return parent, true, nil
}

func (h federationLinkHistory) Children(ctx context.Context, parentUIDs []string) ([]string, error) {
	rows, err := h.tx.QueryContext(ctx, `SELECT l.from_issue_uid`+federationGroupParentLinks+`
   AND l.to_issue_uid IN (SELECT value FROM json_each(?2))`, h.group, encodeFederationUIDArray(parentUIDs))
	if err != nil {
		return nil, fmt.Errorf("list federated children: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var children []string
	for rows.Next() {
		var child string
		if err := rows.Scan(&child); err != nil {
			return nil, fmt.Errorf("scan federated child: %w", err)
		}
		children = append(children, child)
	}
	return children, rows.Err()
}
