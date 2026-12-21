package db

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// FederationLinkScope contains complete keys, except that a parent write
// always selects every parent of the child, including displaced tombstones.
type FederationLinkScope map[FoldLinkKey]struct{}

func linkScopeKey(key FoldLinkKey) FoldLinkKey {
	if key.Type == "parent" {
		key.ToUID = ""
	}
	if key.Type == "related" && key.FromUID > key.ToUID {
		key.FromUID, key.ToUID = key.ToUID, key.FromUID
	}
	return key
}

// Contains reports whether the scope covers the edge, including all parent alternatives for a selected child.
func (s FederationLinkScope) Contains(key FoldLinkKey) bool {
	_, ok := s[linkScopeKey(key)]
	return ok
}

// FederationLinkScopeFor rejects pages that may change endpoint ownership,
// visibility or baseline selection. An empty scope always requires group replay.
func FederationLinkScopeFor(events []FoldEvent) FederationLinkScope {
	scope := FederationLinkScope{}
	for _, event := range events {
		if !FederationEventAffectsLinks(event.Type) {
			continue
		}
		switch event.Type {
		case "issue.linked", "issue.unlinked", "issue.links_changed":
		default:
			return nil
		}
		ops := FederationLinkOperations(event)
		if len(ops) == 0 {
			return nil
		}
		for _, op := range ops {
			if op.Key.FromUID == "" || op.Key.ToUID == "" {
				return nil
			}
			scope[linkScopeKey(op.Key)] = struct{}{}
		}
	}
	return scope
}

// InvalidateLinkProjection marks an accepted raw page that has yet to be
// materialized. Its operation index alone cannot certify the parent graph.
func InvalidateLinkProjection(ctx context.Context, tx *sql.Tx, projectID int64) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM federation_link_coverage WHERE project_id=$1`, projectID)
	return err
}

// InvalidateRowOnlyLink handles legacy writes that bypass the event log.
func InvalidateRowOnlyLink(ctx context.Context, tx *sql.Tx, issueID int64) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM federation_link_coverage WHERE project_id=(SELECT project_id FROM issues WHERE id=$1)`, issueID)
	return err
}

func indexLinkCandidates(ctx context.Context, tx *sql.Tx, event FoldEvent, ops []FederationLinkOperation) error {
	switch event.Type {
	case "issue.created", "issue.snapshot", "issue.moved", "issue.linked", "issue.unlinked", "issue.links_changed":
	default:
		return nil
	}
	for _, op := range ops {
		k := op.Key
		if _, err := tx.ExecContext(ctx, `INSERT INTO federation_link_candidates(event_uid,from_uid,type,to_uid) VALUES($1,$2,$3,$4) ON CONFLICT DO NOTHING`, event.UID, k.FromUID, k.Type, k.ToUID); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM federation_link_gaps WHERE event_uid=$1`, event.UID)
	return err
}

// BackfillFederationLinkIndex runs only under the writer after a group fold.
// Legacy databases have no coverage rows. Raw appends leave a gap even if
// their row ID predates the last accepted page. Rebuild from raw retained
// events so filtering for one relay audience cannot discard another's input.
func BackfillFederationLinkIndex(ctx context.Context, tx *sql.Tx, projects []int64) error {
	scope := federationLinkScope(projects)
	for _, id := range projects {
		var ready bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM federation_link_coverage WHERE project_id=$1 AND scope=$2)`, id, scope).Scan(&ready); err != nil {
			return err
		}
		query := `SELECT uid,type FROM events WHERE project_id=$1 AND type IN ('issue.created','issue.snapshot','issue.moved','issue.linked','issue.unlinked','issue.links_changed')`
		if ready {
			query = `SELECT e.uid,e.type FROM federation_link_gaps g JOIN events e ON e.uid=g.event_uid WHERE g.project_id=$1`
		}
		rows, err := tx.QueryContext(ctx, query, id)
		if err != nil {
			return err
		}
		var missing [][2]string
		for rows.Next() {
			var source [2]string
			if err := rows.Scan(&source[0], &source[1]); err != nil {
				_ = rows.Close()
				return err
			}
			missing = append(missing, source)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for _, source := range missing {
			if err := RecordFederationLinkEvent(ctx, tx, source[0], source[1]); err != nil {
				return err
			}
		}
		if !ready {
			// Check external history once per rebuild. Source and endpoint
			// triggers invalidate coverage when a new relocation can match.
			if _, err := tx.ExecContext(ctx, `INSERT INTO federation_link_coverage(project_id,scope,has_moves)
 VALUES($1,$2,EXISTS(SELECT 1 FROM events m
   WHERE m.type IN ('issue.moved','sync.reset_required') AND m.issue_uid IS NOT NULL
   AND (EXISTS(SELECT 1 FROM issues i WHERE i.uid=m.issue_uid AND i.project_id=$1)
     OR EXISTS(SELECT 1 FROM events h WHERE h.issue_uid=m.issue_uid AND h.project_id=$1))))
 ON CONFLICT(project_id) DO UPDATE SET scope=excluded.scope, has_moves=excluded.has_moves`, id, scope); err != nil {
				return err
			}
		}
	}
	return nil
}

// Leave room for the other parameters in candidate and publication queries.
const maxIndexedLinkScope = 400

// IndexedFederationLinks returns covered operations only for groups where
// membership and eligibility have remained stable. Expand the mutable scope
// for pending endpoints that became resolvable since the last publication.
func IndexedFederationLinks(ctx context.Context, tx *sql.Tx, projects []int64, scope FederationLinkScope) ([]FederationLinkOperation, bool, error) {
	if len(scope) == 0 || len(projects) == 0 || len(scope) > maxIndexedLinkScope || len(projects) > maxIndexedLinkScope {
		return nil, false, nil
	}
	group := federationLinkScope(projects)
	args := make([]any, 0, len(projects)+3)
	var ids []string
	for _, id := range projects {
		var ready bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM federation_link_coverage WHERE project_id=$1 AND scope=$2 AND NOT has_moves)
 AND NOT EXISTS(SELECT 1 FROM federation_link_gaps WHERE project_id=$1)
 AND NOT EXISTS(SELECT 1 FROM events WHERE type='project.author_rewritten' AND project_id=$1)
 AND NOT EXISTS(SELECT 1 FROM federation_bindings WHERE project_id=$1 AND relay_config IS NOT NULL)
 AND NOT EXISTS(SELECT 1 FROM federation_root_keys WHERE project_uid=(SELECT uid FROM projects WHERE id=$1))
 AND NOT EXISTS(SELECT 1 FROM federation_event_provenance WHERE project_uid=(SELECT uid FROM projects WHERE id=$1))`, id, group).Scan(&ready)
		if err != nil || !ready {
			return nil, false, err
		}
		args = append(args, id)
		ids = append(ids, "$"+strconv.Itoa(len(args)))
	}
	members := strings.Join(ids, ",")
	if ok, err := includeResolvedLinks(ctx, tx, scope, group, projects); err != nil || !ok {
		return nil, false, err
	}
	query := `SELECT c.event_uid,o.operations
 FROM federation_link_candidates c JOIN events e ON e.uid=c.event_uid
 LEFT JOIN federation_link_operations o ON o.event_uid=c.event_uid
 WHERE e.project_id IN (` + members + ") AND c.from_uid=$" + strconv.Itoa(len(args)+1) + " AND c.type=$" + strconv.Itoa(len(args)+2)
	var history []FederationLinkOperation
	seen := map[string]bool{}
	for key := range scope {
		statement := query
		params := append(args, key.FromUID, key.Type)
		if key.Type != "parent" {
			statement += " AND c.to_uid=$" + strconv.Itoa(len(args)+3)
			params = append(params, key.ToUID)
		}
		//nolint:gosec // SQL fragments contain only numbered placeholders.
		rows, err := tx.QueryContext(ctx, statement, params...)
		if err != nil {
			return nil, false, err
		}
		for rows.Next() {
			var uid string
			var raw sql.NullString
			if err := rows.Scan(&uid, &raw); err != nil {
				_ = rows.Close()
				return nil, false, err
			}
			if seen[uid] {
				continue
			}
			var ops []FederationLinkOperation
			if !raw.Valid || json.Unmarshal([]byte(raw.String), &ops) != nil || len(ops) == 0 {
				return nil, false, rows.Close()
			}
			for _, op := range ops {
				if op.MoveSnapshot || op.State.Clock.EventUID != uid {
					return nil, false, rows.Close()
				}
				if scope.Contains(op.Key) {
					history = append(history, op)
				}
			}
			seen[uid] = true
		}
		if err := rows.Close(); err != nil {
			return nil, false, err
		}
		if err := rows.Err(); err != nil {
			return nil, false, err
		}
	}
	return history, true, nil
}

func includeResolvedLinks(ctx context.Context, tx *sql.Tx, scope FederationLinkScope, group string, projects []int64) (bool, error) {
	// Probe only queued UIDs against the two partial pending indexes. The
	// writer consumes the queue together with the resulting live changes.
	var arrivals []string
	for _, project := range projects {
		rows, err := tx.QueryContext(ctx, `SELECT issue_uid FROM federation_link_arrivals WHERE project_id=$1`, project)
		if err != nil {
			return false, err
		}
		for rows.Next() {
			var uid string
			if err := rows.Scan(&uid); err != nil {
				_ = rows.Close()
				return false, err
			}
			arrivals = append(arrivals, uid)
			if len(arrivals) > maxIndexedLinkScope {
				return false, rows.Close()
			}
		}
		if err := rows.Close(); err != nil {
			return false, err
		}
		if err := rows.Err(); err != nil {
			return false, err
		}
	}
	for _, uid := range arrivals {
		rows, err := tx.QueryContext(ctx, `SELECT from_uid,to_uid,type FROM federation_link_state WHERE scope=$1 AND pending_from AND from_uid=$2
 UNION ALL SELECT from_uid,to_uid,type FROM federation_link_state WHERE scope=$1 AND pending_to AND to_uid=$2`, group, uid)
		if err != nil {
			return false, err
		}
		for rows.Next() {
			var key FoldLinkKey
			if err := rows.Scan(&key.FromUID, &key.ToUID, &key.Type); err != nil {
				_ = rows.Close()
				return false, err
			}
			scope[linkScopeKey(key)] = struct{}{}
			if len(scope) > maxIndexedLinkScope {
				return false, rows.Close()
			}
		}
		if err := rows.Close(); err != nil {
			return false, err
		}
		if err := rows.Err(); err != nil {
			return false, err
		}
	}
	return true, nil
}

func (s FederationLinkScope) sources() []string {
	unique := map[string]struct{}{}
	for key := range s {
		unique[key.FromUID] = struct{}{}
	}
	return slices.Sorted(maps.Keys(unique))
}

// IndexedLinkRow keeps the database timestamp text intact for row comparison.
type IndexedLinkRow struct {
	ID, FromID, ToID                        int64
	FromUID, ToUID, Type, Author, CreatedAt string
}

// IndexedLinkRows resolves only selected endpoints. A changed parent can
// lengthen paths starting below the child. Read those descendants and the
// proposed parent's ancestors so validation can overlay all batch changes.
func IndexedLinkRows(ctx context.Context, tx *sql.Tx, projects []int64, scope FederationLinkScope, links map[FoldLinkKey]FoldElementState) (map[string]int64, []IndexedLinkRow, error) {
	ids := map[string]int64{}
	endpoints := map[string]struct{}{}
	parents := map[string]string{}
	for key, state := range links {
		if !scope.Contains(key) || !state.Present {
			continue
		}
		endpoints[key.FromUID] = struct{}{}
		endpoints[key.ToUID] = struct{}{}
		if key.Type == "parent" {
			parents[key.FromUID] = key.ToUID
		}
	}
	for uid := range endpoints {
		var id, project int64
		err := tx.QueryRowContext(ctx, `SELECT id,project_id FROM issues WHERE uid=$1`, uid).Scan(&id, &project)
		if err == sql.ErrNoRows {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		if slices.Contains(projects, project) {
			ids[uid] = id
		}
	}
	const selectLinks = `SELECT l.id,l.from_issue_id,l.to_issue_id,l.from_issue_uid,l.to_issue_uid,l.type,l.author,CAST(l.created_at AS TEXT),f.project_id,t.project_id
 FROM links l JOIN issues f ON f.id=l.from_issue_id JOIN issues t ON t.id=l.to_issue_id `
	const parentPaths = `WITH RECURSIVE
 descendants(uid) AS (
 SELECT CAST($1 AS TEXT)
 UNION SELECT l.from_issue_uid FROM descendants d JOIN links l ON l.to_issue_uid=d.uid WHERE l.type='parent'
 ),
 ancestors(uid) AS (
 SELECT CAST($2 AS TEXT)
 UNION SELECT l.to_issue_uid FROM ancestors a JOIN links l ON l.from_issue_uid=a.uid WHERE l.type='parent'
 )
 ` + selectLinks + `WHERE l.type='parent' AND l.from_issue_uid IN (SELECT uid FROM descendants UNION SELECT uid FROM ancestors)`
	var existing []IndexedLinkRow
	for key := range scope {
		var rows *sql.Rows
		var err error
		if key.Type == "parent" {
			rows, err = tx.QueryContext(ctx, parentPaths, key.FromUID, parents[key.FromUID])
		} else {
			rows, err = tx.QueryContext(ctx, selectLinks+`WHERE l.type=$1 AND ((l.from_issue_uid=$2 AND l.to_issue_uid=$3) OR (l.type='related' AND l.from_issue_uid=$3 AND l.to_issue_uid=$2))`, key.Type, key.FromUID, key.ToUID)
		}
		if err != nil {
			return nil, nil, err
		}
		for rows.Next() {
			var row IndexedLinkRow
			var from, to int64
			if err := rows.Scan(&row.ID, &row.FromID, &row.ToID, &row.FromUID, &row.ToUID, &row.Type, &row.Author, &row.CreatedAt, &from, &to); err != nil {
				_ = rows.Close()
				return nil, nil, err
			}
			if slices.Contains(projects, from) && slices.Contains(projects, to) {
				existing = append(existing, row)
			}
		}
		if err := rows.Close(); err != nil {
			return nil, nil, err
		}
		if err := rows.Err(); err != nil {
			return nil, nil, err
		}
	}
	return ids, existing, nil
}
