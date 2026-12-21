package db

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"maps"
	"reflect"
	"slices"
	"strings"
)

// FederationLinkVerification keeps the relay-filtered reference and the
// resolved endpoints together for both live rows and pending tombstones.
type FederationLinkVerification struct {
	Matches bool
	Issues  map[string]int64
	States  map[FoldLinkKey]FoldElementState
}

type derivedDrift struct {
	tables  []string
	folds   []string
	sources []string
}

// Checkpoints are optional and can legitimately lag the journal. Recompute
// exactly the covered prefix, never trusting the checkpoint as a replay seed.
// Prefer the current holder over historical projects when an issue moved.
func (d *derivedDrift) checkFolds(ctx context.Context, tx *sql.Tx, id int64, scan func(*sql.Rows) ([]FoldEvent, error)) error {
	rows, err := tx.QueryContext(ctx, `SELECT f.issue_uid,f.state,
 EXISTS(SELECT 1 FROM events e WHERE e.id=f.covered_id AND e.issue_uid=f.issue_uid AND e.project_id=$1)
 FROM federation_issue_folds f LEFT JOIN issues i ON i.uid=f.issue_uid
 WHERE i.project_id=$1 OR (i.id IS NULL AND EXISTS(
 SELECT 1 FROM events e WHERE e.issue_uid=f.issue_uid AND e.project_id=$1))`, id)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	stored := map[string]string{}
	for rows.Next() {
		var uid, raw string
		var valid bool
		if err := rows.Scan(&uid, &raw, &valid); err != nil {
			return err
		}
		if !valid {
			d.folds = append(d.folds, uid)
			continue
		}
		stored[uid] = raw
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for batch := range slices.Chunk(slices.Sorted(maps.Keys(stored)), issueFoldChunk) {
		args, slots := linkEventParameters(batch)
		//nolint:gosec // Only numbered placeholders enter the query.
		prefix, err := tx.QueryContext(ctx, `SELECT e.uid,e.origin_instance_uid,p.uid,e.issue_uid,e.related_issue_uid,
 e.type,e.actor,e.payload,e.hlc_physical_ms,e.hlc_counter,e.created_at
 FROM federation_issue_folds f JOIN events e ON e.issue_uid=f.issue_uid AND e.id<=f.covered_id
 JOIN projects p ON p.id=e.project_id WHERE f.issue_uid IN (`+strings.Join(slots, ",")+")", args...)
		if err != nil {
			return err
		}
		events, err := scan(prefix)
		if err != nil {
			return err
		}
		byIssue := map[string][]FoldEvent{}
		for _, event := range events {
			byIssue[event.IssueUID] = append(byIssue[event.IssueUID], event)
		}
		for _, uid := range batch {
			want, ok := ContinueIssueFold(IssueFoldState{}, byIssue[uid])
			var got IssueFoldState
			if !ok || json.Unmarshal([]byte(stored[uid]), &got) != nil || !reflect.DeepEqual(got, want) {
				d.folds = append(d.folds, uid)
			}
		}
	}
	if len(d.folds) > 0 {
		d.tables = append(d.tables, "federation_issue_folds")
	}
	return nil
}

// Compare against raw retained payloads, including events whose final
// operation disappeared. A relay audience can see fewer than these writes.
// Gaps also fire when an indexed candidate is altered. Compare any stored
// rows, but only require an absent index for covered, gap-free sources.
func (d *derivedDrift) checkSources(ctx context.Context, tx *sql.Tx, id int64) error {
	rows, err := tx.QueryContext(ctx, `SELECT e.uid,p.uid,COALESCE(e.issue_uid,''),e.type,e.actor,e.origin_instance_uid,
 e.hlc_physical_ms,e.hlc_counter,e.payload,o.operations
 FROM events e JOIN projects p ON p.id=e.project_id
 LEFT JOIN federation_link_operations o ON o.event_uid=e.uid
 WHERE e.project_id=$1 AND (o.event_uid IS NOT NULL
 OR EXISTS(SELECT 1 FROM federation_link_candidates c WHERE c.event_uid=e.uid)
 OR (e.type IN ('issue.created','issue.snapshot','issue.moved','issue.linked','issue.unlinked','issue.links_changed')
 AND EXISTS(SELECT 1 FROM federation_link_coverage WHERE project_id=$1)
 AND NOT EXISTS(SELECT 1 FROM federation_link_gaps g WHERE g.event_uid=e.uid)))`, id)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	want := map[string]map[FoldLinkKey]bool{}
	for rows.Next() {
		var e FoldEvent
		var payload string
		var raw sql.NullString
		if err := rows.Scan(&e.UID, &e.ProjectUID, &e.IssueUID, &e.Type, &e.Actor, &e.OriginInstanceUID, &e.HLCPhysicalMS, &e.HLCCounter, &payload, &raw); err != nil {
			return err
		}
		e.Payload = []byte(payload)
		ops := FederationLinkOperations(e)
		var stored []FederationLinkOperation
		if raw.Valid != (len(ops) > 0) || (raw.Valid && (json.Unmarshal([]byte(raw.String), &stored) != nil || !slices.Equal(ops, stored))) {
			d.tables = append(d.tables, "federation_link_operations")
			d.sources = append(d.sources, e.UID)
		}
		for _, op := range ops {
			if want[e.UID] == nil {
				want[e.UID] = map[FoldLinkKey]bool{}
			}
			want[e.UID][op.Key] = true
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	keys, err := tx.QueryContext(ctx, `SELECT c.event_uid,c.from_uid,c.type,c.to_uid FROM federation_link_candidates c JOIN events e ON e.uid=c.event_uid WHERE e.project_id=$1`, id)
	if err != nil {
		return err
	}
	defer func() { _ = keys.Close() }()
	for keys.Next() {
		var uid string
		var k FoldLinkKey
		if err := keys.Scan(&uid, &k.FromUID, &k.Type, &k.ToUID); err != nil {
			return err
		}
		if !want[uid][k] {
			d.tables = append(d.tables, "federation_link_candidates")
			d.sources = append(d.sources, uid)
		}
		delete(want[uid], k)
	}
	if err := keys.Err(); err != nil {
		return err
	}
	for uid, missing := range want {
		if len(missing) > 0 {
			d.tables = append(d.tables, "federation_link_candidates")
			d.sources = append(d.sources, uid)
		}
	}
	return nil
}

func (d *derivedDrift) checkGroup(ctx context.Context, tx *sql.Tx, ids []int64, links FederationLinkVerification) error {
	scope := federationLinkScope(ids)
	ready := true
	for _, id := range ids {
		var wrong, cold bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM federation_link_coverage c WHERE project_id=$1 AND
 scope=$2 AND has_moves<>EXISTS(SELECT 1 FROM events m
 WHERE m.type IN ('issue.moved','sync.reset_required') AND m.issue_uid IS NOT NULL
 AND (EXISTS(SELECT 1 FROM issues i WHERE i.uid=m.issue_uid AND i.project_id=$1)
 OR EXISTS(SELECT 1 FROM events h WHERE h.issue_uid=m.issue_uid AND h.project_id=$1)))),
 NOT EXISTS(SELECT 1 FROM federation_link_coverage WHERE project_id=$1 AND scope=$2) OR
 EXISTS(SELECT 1 FROM federation_link_gaps g WHERE g.project_id=$1
 AND NOT EXISTS(SELECT 1 FROM federation_link_operations o WHERE o.event_uid=g.event_uid)) OR
 EXISTS(SELECT 1 FROM federation_link_arrivals WHERE project_id=$1)`, id, scope).Scan(&wrong, &cold)
		if err != nil {
			return err
		}
		if wrong {
			d.tables = append(d.tables, "federation_link_coverage")
		}
		if cold {
			ready = false
		}
	}
	// The writer retires winners on local mutations. Gaps and arrivals
	// also defer publication until replay catches up. Live links were
	// compared independently and remain authoritative in these cases.
	if !ready {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT from_uid,to_uid,type,event_uid,state,pending_from,pending_to FROM federation_link_state WHERE scope=$1`, scope)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	missing := maps.Clone(links.States)
	for rows.Next() {
		var k FoldLinkKey
		var actual shadowLinkRow
		if err := rows.Scan(&k.FromUID, &k.ToUID, &k.Type, &actual.uid, &actual.state, &actual.fromMissing, &actual.toMissing); err != nil {
			return err
		}
		state, ok := missing[k]
		delete(missing, k)
		var stored FoldElementState
		if !ok || actual.uid != state.Clock.EventUID || json.Unmarshal([]byte(actual.state), &stored) != nil || stored != state ||
			actual.fromMissing != (state.Present && links.Issues[k.FromUID] == 0) || actual.toMissing != (state.Present && links.Issues[k.ToUID] == 0) {
			d.tables = append(d.tables, "federation_link_state")
		}
	}
	if len(missing) > 0 {
		d.tables = append(d.tables, "federation_link_state")
	}
	return rows.Err()
}

// Invalidate untrusted acceleration data under the writer. Full group
// publication repopulates link sources and replaces the entire winner set.
// A discarded optional checkpoint is reseeded on its next eligible batch.
func (d *derivedDrift) discard(ctx context.Context, tx *sql.Tx, ids []int64) error {
	slices.Sort(d.folds)
	for _, uid := range slices.Compact(d.folds) {
		if _, err := tx.ExecContext(ctx, `DELETE FROM federation_issue_folds WHERE issue_uid=$1`, uid); err != nil {
			return err
		}
	}
	slices.Sort(d.sources)
	for _, uid := range slices.Compact(d.sources) {
		if err := clearLinkOperations(ctx, tx, uid); err != nil {
			return err
		}
	}
	for _, id := range ids {
		if err := InvalidateLinkProjection(ctx, tx, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM federation_link_gaps WHERE project_id=$1`, id); err != nil {
			return err
		}
	}
	return nil
}
