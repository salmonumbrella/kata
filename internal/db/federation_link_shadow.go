package db

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// RefreshFederationLinkEvent invalidates a retained source after an in-place
// change. Its replacement may have no operations (for example a stripped
// snapshot). The next eligible group fold rematerializes affected edges.
func RefreshFederationLinkEvent(ctx context.Context, tx *sql.Tx, uid, kind string) error {
	if !FederationEventAffectsLinks(kind) {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM federation_link_state WHERE event_uid=$1`, uid); err != nil {
		return err
	}
	return RecordFederationLinkEvent(ctx, tx, uid, kind)
}

func clearLinkOperations(ctx context.Context, tx *sql.Tx, uid string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM federation_link_candidates WHERE event_uid=$1`, uid); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM federation_link_operations WHERE event_uid=$1`, uid)
	return err
}

// RecordFederationLinkAppend uses the row returned by the normal event
// writer, avoiding a second event lookup for local writes and remote pages.
func RecordFederationLinkAppend(ctx context.Context, tx *sql.Tx, event Event, local bool) error {
	if !FederationEventAffectsLinks(event.Type) {
		return nil
	}
	source := FoldEvent{
		UID: event.UID, ProjectUID: event.ProjectUID, IssueUID: EventIssueUID(event.IssueUID),
		Type: event.Type, Actor: event.Actor, Payload: []byte(event.Payload),
		OriginInstanceUID: event.OriginInstanceUID, HLCPhysicalMS: event.HLCPhysicalMS, HLCCounter: event.HLCCounter,
	}
	keys := FederationLinkOperations(source)
	if err := recordLinkOperations(ctx, tx, source, keys); err != nil {
		return err
	}
	if !local {
		return nil
	}
	// Local link mutations write the live graph directly. Retire the
	// affected winners before invalidating coverage, even for an unlink
	// that leaves no live row to discover on the next page.
	for _, op := range keys {
		key := linkScopeKey(op.Key)
		if _, err := tx.ExecContext(ctx, `DELETE FROM federation_link_state
 WHERE scope=(SELECT scope FROM federation_link_coverage WHERE project_id=$1)
 AND from_uid=$2 AND type=$3 AND ($3='parent' OR to_uid=$4)`, event.ProjectID, key.FromUID, key.Type, key.ToUID); err != nil {
			return err
		}
	}
	if len(keys) > 0 {
		return InvalidateLinkProjection(ctx, tx, event.ProjectID)
	}
	return nil
}

// RecordFederationLinkEvent stores the unfiltered writes. Relay eligibility
// belongs to a binding group and can change after an event is accepted.
func RecordFederationLinkEvent(ctx context.Context, tx *sql.Tx, uid, kind string) error {
	switch kind {
	case "issue.created", "issue.snapshot", "issue.moved", "issue.linked", "issue.unlinked", "issue.links_changed":
	default:
		return nil
	}
	var event FoldEvent
	var payload string
	err := tx.QueryRowContext(ctx, `SELECT e.uid,p.uid,COALESCE(e.issue_uid,''),e.type,e.actor,e.origin_instance_uid,e.hlc_physical_ms,e.hlc_counter,e.payload
 FROM events e JOIN projects p ON p.id=e.project_id WHERE e.uid=$1`, uid).Scan(&event.UID, &event.ProjectUID, &event.IssueUID, &event.Type, &event.Actor, &event.OriginInstanceUID, &event.HLCPhysicalMS, &event.HLCCounter, &payload)
	if err != nil {
		return err
	}
	event.Payload = []byte(payload)
	// Re-reading a retained source must replace its previous key set, even
	// when redaction removed the final operation. Fresh appends skip this.
	if err := clearLinkOperations(ctx, tx, uid); err != nil {
		return err
	}
	return recordLinkOperations(ctx, tx, event, FederationLinkOperations(event))
}

func recordLinkOperations(ctx context.Context, tx *sql.Tx, event FoldEvent, ops []FederationLinkOperation) error {
	if len(ops) == 0 {
		return indexLinkCandidates(ctx, tx, event, nil)
	}
	encoded, err := json.Marshal(ops)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO federation_link_operations(event_uid,operations) VALUES($1,$2)
 ON CONFLICT(event_uid) DO UPDATE SET operations=excluded.operations
 WHERE federation_link_operations.operations<>excluded.operations`, event.UID, string(encoded))
	if err != nil {
		return err
	}
	return indexLinkCandidates(ctx, tx, event, ops)
}

// FederationLinkShadow survives read-only preparation. Publish it only after
// the materialization's event, endpoint and membership fences have passed.
type FederationLinkShadow struct {
	backfill map[string]string
	links    map[FoldLinkKey]FoldElementState
}

// PrepareIndexedLinks replays only covered operations. SQLite also supplies
// fresh events from its read-only preparation, before insertion.
func PrepareIndexedLinks(ops []FederationLinkOperation, fresh []FoldEvent, scope FederationLinkScope) (FoldProjection, *FederationLinkShadow) {
	for _, event := range fresh {
		ops = append(ops, FederationLinkOperations(event)...)
	}
	links := ReplayFederationLinks(ops, nil)
	maps.DeleteFunc(links, func(k FoldLinkKey, _ FoldElementState) bool { return !scope.Contains(k) })
	return FoldProjection{Links: links}, &FederationLinkShadow{links: maps.Clone(links)}
}

// PrepareFederationLinkShadow receives the authoritative relay-filtered event
// set, including any fresh events not yet inserted by the SQLite writer.
// Never infer coverage from a maximum row ID or use a raw operation hidden by
// a relay filter. Keep the full reference result on any disagreement.
func PrepareFederationLinkShadow(ctx context.Context, tx *sql.Tx, events []FoldEvent) (FoldProjection, *FederationLinkShadow, error) {
	reference := FoldEvents(events)
	shadow := &FederationLinkShadow{backfill: map[string]string{}}
	if events == nil {
		// Publish an empty group so lingering edges are removed.
		shadow.links = maps.Clone(reference.Links)
		return reference, shadow, nil
	}
	expected := make(map[string][]FederationLinkOperation)
	sources := make(map[string]int)
	var uids []string
	var history []FoldEvent
	for i, event := range events {
		switch event.Type {
		case "issue.snapshot", "issue.created", "issue.moved", "project.author_rewritten":
			history = append(history, event)
		}
		if ops := FederationLinkOperations(event); len(ops) > 0 {
			if _, ok := expected[event.UID]; !ok {
				uids = append(uids, event.UID)
			}
			sources[event.UID] = i
			expected[event.UID] = ops
			shadow.backfill[event.UID] = event.Type
		}
	}
	var ordered []FederationLinkOperation
	mixed := make(map[string][]FederationLinkOperation)
	for batch := range slices.Chunk(uids, 400) {
		args, placeholders := linkEventParameters(batch)
		//nolint:gosec // The dynamic list contains only numbered placeholders.
		rows, err := tx.QueryContext(ctx, `SELECT event_uid,operations FROM federation_link_operations WHERE event_uid IN (`+strings.Join(placeholders, ",")+")", args...)
		if err != nil {
			return FoldProjection{}, nil, err
		}
		for rows.Next() {
			var uid, raw string
			if err := rows.Scan(&uid, &raw); err != nil {
				_ = rows.Close()
				return FoldProjection{}, nil, err
			}
			var ops []FederationLinkOperation
			if json.Unmarshal([]byte(raw), &ops) != nil {
				continue
			}
			if slices.Equal(ops, expected[uid]) {
				ordered = append(ordered, ops...)
				delete(shadow.backfill, uid)
			} else if len(ops) > len(expected[uid]) {
				// A relay filter can remove additions and renumber the rest.
				mixed[uid] = ops
			}
		}
		if err := rows.Close(); err != nil {
			return FoldProjection{}, nil, err
		}
		if err := rows.Err(); err != nil {
			return FoldProjection{}, nil, err
		}
	}
	for uid := range shadow.backfill {
		ordered = append(ordered, expected[uid]...)
	}
	// Only filtered operations enter replay. Check larger stored sets against
	// the retained payload in batches before scheduling repairs under the writer.
	for batch := range slices.Chunk(slices.Sorted(maps.Keys(mixed)), 400) {
		args, placeholders := linkEventParameters(batch)
		//nolint:gosec // The dynamic list contains only numbered placeholders.
		rows, err := tx.QueryContext(ctx, `SELECT uid,payload FROM events WHERE uid IN (`+strings.Join(placeholders, ",")+")", args...)
		if err != nil {
			return FoldProjection{}, nil, err
		}
		for rows.Next() {
			var uid, payload string
			if err := rows.Scan(&uid, &payload); err != nil {
				_ = rows.Close()
				return FoldProjection{}, nil, err
			}
			source := events[sources[uid]]
			source.Payload = []byte(payload)
			if slices.Equal(mixed[uid], FederationLinkOperations(source)) {
				delete(shadow.backfill, uid)
			}
		}
		if err := rows.Close(); err != nil {
			return FoldProjection{}, nil, err
		}
		if err := rows.Err(); err != nil {
			return FoldProjection{}, nil, err
		}
	}
	replay := ReplayFederationLinks(ordered, history)
	reference.Links = checkedLinkReplay(ctx, slog.Default(), reference.Links, replay)
	// SQLite removes unchanged and missing edges from the apply map.
	shadow.links = maps.Clone(reference.Links)
	return reference, shadow, nil
}

func linkEventParameters(batch []string) ([]any, []string) {
	args := make([]any, len(batch))
	placeholders := make([]string, len(batch))
	for i, uid := range batch {
		args[i] = uid
		placeholders[i] = "$" + strconv.Itoa(i+1)
	}
	return args, placeholders
}

func checkedLinkReplay(ctx context.Context, logger *slog.Logger, reference, replay map[FoldLinkKey]FoldElementState) map[FoldLinkKey]FoldElementState {
	if maps.Equal(replay, reference) {
		return replay
	}
	logger.WarnContext(ctx, "federation link replay disagreed with full fold, using full fold",
		"reference_edges", len(reference), "replay_edges", len(replay))
	return reference
}

// Bound the PostgreSQL primary key even for groups with thousands of projects.
func federationLinkScope(projects []int64) string {
	group := slices.Clone(projects)
	slices.Sort(group)
	return fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprint(group))))
}

type shadowLinkRow struct {
	uid, state             string
	fromMissing, toMissing bool
}

// InvalidateFederationLinkGroup removes the retired membership before its
// replacement is reconciled. Operations remain attached to retained events.
func InvalidateFederationLinkGroup(ctx context.Context, tx *sql.Tx, members []int64, changed int64, leaving bool) error {
	group := slices.Clone(members)
	if leaving {
		if slices.Contains(group, changed) {
			return nil
		}
		group = append(group, changed)
	} else {
		group = slices.DeleteFunc(group, func(id int64) bool { return id == changed })
	}
	if len(group) == 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM federation_link_state WHERE scope=$1`, federationLinkScope(group))
	return err
}

// Publish replaces exactly the replayed scope. Persist missing flags even
// when neither endpoint has a row. Tombstones never acquire pending flags.
func (s *FederationLinkShadow) Publish(ctx context.Context, tx *sql.Tx, projects []int64, selected FederationLinkScope, ids map[string]int64) error {
	if s == nil || len(projects) == 0 {
		return nil
	}
	for _, uid := range slices.Sorted(maps.Keys(s.backfill)) {
		if err := RecordFederationLinkEvent(ctx, tx, uid, s.backfill[uid]); err != nil {
			return err
		}
	}
	if len(selected) == 0 {
		if err := BackfillFederationLinkIndex(ctx, tx, projects); err != nil {
			return err
		}
	}
	children := selected.sources()
	if len(children) > maxIndexedLinkScope {
		return fmt.Errorf("link publication exceeds indexed scope")
	}
	for _, project := range projects {
		if _, err := tx.ExecContext(ctx, `DELETE FROM federation_link_arrivals WHERE project_id=$1`, project); err != nil {
			return err
		}
	}
	scope := federationLinkScope(projects)
	existing := map[FoldLinkKey]shadowLinkRow{}
	var query strings.Builder
	query.WriteString(`SELECT from_uid,to_uid,type,event_uid,state,pending_from,pending_to FROM federation_link_state WHERE scope=$1`)
	args := []any{scope}
	if len(children) > 0 {
		query.WriteString(" AND from_uid IN (")
		for i, child := range children {
			if i > 0 {
				query.WriteByte(',')
			}
			args = append(args, child)
			query.WriteByte('$')
			query.WriteString(strconv.Itoa(len(args)))
		}
		query.WriteByte(')')
	}
	//nolint:gosec // Only numbered bind positions are concatenated.
	rows, err := tx.QueryContext(ctx, query.String(), args...)
	if err != nil {
		return err
	}
	for rows.Next() {
		var key FoldLinkKey
		var row shadowLinkRow
		if err := rows.Scan(&key.FromUID, &key.ToUID, &key.Type, &row.uid, &row.state, &row.fromMissing, &row.toMissing); err != nil {
			_ = rows.Close()
			return err
		}
		if len(children) == 0 || selected.Contains(key) {
			existing[key] = row
		}
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for key, state := range s.links {
		if len(children) > 0 && !selected.Contains(key) {
			continue
		}
		_, from := ids[key.FromUID]
		_, to := ids[key.ToUID]
		encoded, err := json.Marshal(state)
		if err != nil {
			return err
		}
		row := shadowLinkRow{state.Clock.EventUID, string(encoded), state.Present && !from, state.Present && !to}
		old, found := existing[key]
		delete(existing, key)
		if found && old == row {
			continue
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO federation_link_state(scope,from_uid,to_uid,type,event_uid,state,pending_from,pending_to)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8) ON CONFLICT(scope,from_uid,to_uid,type) DO UPDATE SET
 event_uid=excluded.event_uid,state=excluded.state,pending_from=excluded.pending_from,pending_to=excluded.pending_to`, scope, key.FromUID, key.ToUID, key.Type, row.uid, row.state, row.fromMissing, row.toMissing)
		if err != nil {
			return err
		}
	}
	for key := range existing {
		if _, err := tx.ExecContext(ctx, `DELETE FROM federation_link_state WHERE scope=$1 AND from_uid=$2 AND to_uid=$3 AND type=$4`, scope, key.FromUID, key.ToUID, key.Type); err != nil {
			return err
		}
	}
	return nil
}
