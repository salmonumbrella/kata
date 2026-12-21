package db

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// IssueFoldBatch is scoped to the transaction that read its event suffix.
// Checkpoints are encoded before row preparation can remove unchanged entries.
type IssueFoldBatch struct {
	Projection FoldProjection
	Events     []FoldEvent
	encoded    map[string]string
}

// Bound SQL parameters and statement size for unusually wide scopes.
const issueFoldChunk = 500

type issueFoldCursor struct {
	state   IssueFoldState
	covered int64
	pending []FoldEvent
}

// PrepareIssueFoldBatch returns nil for a scope needing ordinary replay.
// pending contains only events not yet in the log (SQLite hub ingestion).
// An issue's insertion order bounds I/O, never the winner of a conflict.
// Read every event after coverage, including writes omitted from the page.
// Retry delayed clocks together without rereading the other issues.
func PrepareIssueFoldBatch(ctx context.Context, tx *sql.Tx, projectID int64, scope []string, pending []FoldEvent, scan func(*sql.Rows) ([]FoldEvent, error)) (*IssueFoldBatch, error) {
	if len(scope) == 0 {
		return nil, nil
	}
	var project string
	var unsupported bool
	if err := tx.QueryRowContext(ctx, `SELECT uid,
 EXISTS(SELECT 1 FROM issue_sync_bindings WHERE project_id=p.id)
 OR EXISTS(SELECT 1 FROM events WHERE project_id=p.id AND type='project.author_rewritten')
 FROM projects p WHERE id=$1`, projectID).Scan(&project, &unsupported); err != nil || unsupported {
		return nil, err
	}
	cursors := make(map[string]issueFoldCursor, len(scope))
	for _, uid := range scope {
		cursors[uid] = issueFoldCursor{}
	}
	for _, e := range pending {
		c, ok := cursors[e.IssueUID]
		if !ok || e.ProjectUID != project || !supportsIssueContinuation(e.Type) {
			return nil, nil
		}
		c.pending = append(c.pending, e)
		cursors[e.IssueUID] = c
	}
	batch := &IssueFoldBatch{Projection: FoldEvents(nil), encoded: make(map[string]string, len(cursors))}
	for ids := range slices.Chunk(slices.Sorted(maps.Keys(cursors)), issueFoldChunk) {
		if err := loadIssueFoldCursors(ctx, tx, project, ids, cursors); err != nil {
			return nil, err
		}
		for len(ids) > 0 {
			tails, err := readIssueFoldTails(ctx, tx, ids, cursors, scan)
			if err != nil {
				return nil, err
			}
			var retry []string
			for _, uid := range ids {
				cursor := cursors[uid]
				tail := append(tails[uid], cursor.pending...)
				for _, e := range tail {
					if e.ProjectUID != project || !supportsIssueContinuation(e.Type) {
						return nil, nil
					}
					if err := ValidateFederationEntries(e.Type, e.UID, e.Payload); err != nil {
						return nil, err
					}
				}
				state := cursor.state
				if len(tail) > 0 || cursor.covered == 0 {
					next, ok := ContinueIssueFold(state, tail)
					if !ok {
						if cursor.covered == 0 {
							return nil, nil
						}
						cursors[uid] = issueFoldCursor{pending: cursor.pending}
						retry = append(retry, uid)
						continue
					}
					state = next
					raw, err := json.Marshal(state)
					if err != nil {
						return nil, err
					}
					batch.encoded[uid] = string(raw)
					batch.Events = append(batch.Events, tail...)
				}
				// Only the combined history fold preserves warning order across issues.
				if len(state.Warnings) > 0 || !batch.mergeIssue(state) {
					return nil, nil
				}
			}
			ids = retry
		}
	}
	return batch, nil
}

// Duplicate comment IDs across issues require the ordinary combined fold.
func (b *IssueFoldBatch) mergeIssue(state IssueFoldState) bool {
	p := &b.Projection
	uid := state.Issue.UID
	p.Issues[uid] = state.Issue
	if len(state.Metadata) > 0 {
		p.IssueMetadata[uid] = state.Metadata
	}
	for id, comment := range state.Comments {
		if _, exists := p.Comments[id]; exists {
			return false
		}
		p.Comments[id] = comment
	}
	maps.Copy(p.Labels, state.Labels)
	return true
}

func loadIssueFoldCursors(ctx context.Context, tx *sql.Tx, project string, ids []string, cursors map[string]issueFoldCursor) error {
	args := make([]any, len(ids))
	params := make([]string, len(ids))
	for i, id := range ids {
		args[i] = id
		params[i] = fmt.Sprintf("$%d", i+1)
	}
	// Keep SQLite on checkpoint lookups followed by event primary keys.
	// Starting at the project can scan its entire event history.
	//nolint:gosec // Only generated positional placeholders enter the query.
	rows, err := tx.QueryContext(ctx, `SELECT f.issue_uid,f.covered_id,f.state
 FROM federation_issue_folds f CROSS JOIN events e CROSS JOIN projects p
 WHERE e.id=f.covered_id AND e.issue_uid=f.issue_uid AND p.id=e.project_id
 AND f.issue_uid IN (`+strings.Join(params, ",")+`) AND p.uid=$`+fmt.Sprint(len(ids)+1), append(args, project)...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var uid, raw string
		var covered int64
		if err := rows.Scan(&uid, &covered, &raw); err != nil {
			return err
		}
		var state IssueFoldState
		if covered > 0 && json.Unmarshal([]byte(raw), &state) == nil &&
			state.Issue.UID == uid && state.Issue.ProjectUID == project &&
			state.Highest.EventUID != "" && state.MetadataKeys != nil && state.Comments != nil {
			cursor := cursors[uid]
			cursor.state, cursor.covered = state, covered
			cursors[uid] = cursor
		}
	}
	return errors.Join(rows.Err(), rows.Close())
}

// Explicit casts give PostgreSQL's VALUES parameters their column types.
// SQLite and PostgreSQL both bind the numbered parameters in textual order.
func issueFoldPairs(ids []string, integer bool, value func(string) any) (string, []any) {
	var sqlText strings.Builder
	args := make([]any, 0, 2*len(ids))
	typ := "TEXT"
	if integer {
		typ = "BIGINT"
	}
	for i, uid := range ids {
		if i > 0 {
			sqlText.WriteByte(',')
		}
		fmt.Fprintf(&sqlText, "(CAST($%d AS TEXT),CAST($%d AS %s))", 2*i+1, 2*i+2, typ)
		args = append(args, uid, value(uid))
	}
	return sqlText.String(), args
}

func readIssueFoldTails(ctx context.Context, tx *sql.Tx, ids []string, cursors map[string]issueFoldCursor, scan func(*sql.Rows) ([]FoldEvent, error)) (map[string][]FoldEvent, error) {
	values, args := issueFoldPairs(ids, true, func(uid string) any { return cursors[uid].covered })
	// Keep the small scope outermost on SQLite. ContinueIssueFold supplies
	// full clock ordering, so the database need not sort by insertion ID.
	//nolint:gosec // Only generated positional placeholders enter the query.
	rows, err := tx.QueryContext(ctx, `WITH scope(uid,covered) AS (VALUES `+values+`)
 SELECT e.uid,e.origin_instance_uid,p.uid,e.issue_uid,e.related_issue_uid,
 e.type,e.actor,e.payload,e.hlc_physical_ms,e.hlc_counter,e.created_at
 FROM scope s CROSS JOIN events e JOIN projects p ON p.id=e.project_id
 WHERE e.issue_uid=s.uid AND e.id>s.covered`, args...)
	if err != nil {
		return nil, err
	}
	events, err := scan(rows)
	if err != nil {
		return nil, err
	}
	tails := make(map[string][]FoldEvent, len(ids))
	for _, e := range events {
		tails[e.IssueUID] = append(tails[e.IssueUID], e)
	}
	return tails, nil
}

// ExcludeGenerated keeps the prior checkpoint for each issue with writes
// outside the prepared page. The next suffix read includes those writes.
func (b *IssueFoldBatch) ExcludeGenerated(events []Event) {
	if b == nil {
		return
	}
	for _, event := range events {
		delete(b.encoded, EventIssueUID(event.IssueUID))
	}
}

// Save runs after pending events are inserted under the same SQLite writer
// snapshot or PostgreSQL serializable transaction as preparation.
func (b *IssueFoldBatch) Save(ctx context.Context, tx *sql.Tx) error {
	if b == nil {
		return nil
	}
	for ids := range slices.Chunk(slices.Sorted(maps.Keys(b.encoded)), issueFoldChunk) {
		values, args := issueFoldPairs(ids, false, func(uid string) any { return b.encoded[uid] })
		// WHERE disambiguates SQLite's SELECT ... ON CONFLICT grammar.
		//nolint:gosec // Only generated positional placeholders enter the query.
		_, err := tx.ExecContext(ctx, `WITH changes(uid,state) AS (VALUES `+values+`)
 INSERT INTO federation_issue_folds(issue_uid,covered_id,state)
 SELECT c.uid,(SELECT MAX(e.id) FROM events e WHERE e.issue_uid=c.uid),c.state
 FROM changes c WHERE true ORDER BY c.uid
 ON CONFLICT(issue_uid) DO UPDATE SET covered_id=excluded.covered_id,state=excluded.state`, args...)
		if err != nil {
			return err
		}
	}
	return nil
}
