package db

import (
	"bytes"
	"context"
	"database/sql"
	"maps"
	"reflect"
	"slices"
)

type lifecycleFoldKey struct{}

type lifecycleFold struct {
	events     []FoldEvent
	projection FoldProjection
}

// PrepareLifecycleFold consumes a private snapshot. It carries no write
// authority and survives only for this request. The caller must not modify
// events or their payloads once passed here.
func PrepareLifecycleFold(ctx context.Context, events []FoldEvent) (context.Context, error) {
	if err := ctx.Err(); err != nil {
		return ctx, err
	}
	return withLifecycleFold(ctx, events, FoldEvents(events)), ctx.Err()
}

func withLifecycleFold(ctx context.Context, events []FoldEvent, projection FoldProjection) context.Context {
	return context.WithValue(ctx, lifecycleFoldKey{}, &lifecycleFold{events, projection})
}

// LifecycleFold uses the actual post-mutation event stream as the authority.
// A concurrent edit, a relocation, or a newly retained receipt can invalidate
// the prediction. Keep the existing locked replay in those cases.
func LifecycleFold(ctx context.Context, events []FoldEvent) FoldProjection {
	prepared := matchingLifecycleFold(ctx, events)
	if prepared == nil {
		return FoldEvents(events)
	}
	// RestrictFoldProject mutates these maps. A serializable transaction may
	// retry using the same prepared input.
	p := prepared.projection
	p.Issues = maps.Clone(p.Issues)
	p.Comments = maps.Clone(p.Comments)
	p.Labels = maps.Clone(p.Labels)
	return p
}

func matchingLifecycleFold(ctx context.Context, events []FoldEvent) *lifecycleFold {
	prepared, _ := ctx.Value(lifecycleFoldKey{}).(*lifecycleFold)
	if prepared == nil {
		return nil
	}
	// ReplaceRelayHistory retains local catalog rows before inserting the
	// checkpoint. Only this projection-neutral prefix may be absent from
	// the signed snapshot. Compare every checkpoint event in order.
	if extra := len(events) - len(prepared.events); events != nil && extra > 0 {
		relay, _ := ctx.Value(preparedRelayResetKey{}).(*preparedRelayReset)
		if relay == nil {
			return nil
		}
		for _, event := range events[:extra] {
			if event.ProjectUID != relay.pin.ProjectUID || event.IssueUID != "" || !slices.Contains(relayResetRetainedEventTypes, event.Type) {
				return nil
			}
		}
		events = events[extra:]
	}
	if !slices.EqualFunc(prepared.events, events, equalLifecycleEvent) {
		return nil
	}
	return prepared
}

func equalLifecycleEvent(a, b FoldEvent) bool {
	return a.UID == b.UID && a.OriginInstanceUID == b.OriginInstanceUID &&
		a.ProjectUID == b.ProjectUID && a.IssueUID == b.IssueUID &&
		a.RelatedIssueUID == b.RelatedIssueUID && a.Type == b.Type &&
		a.Actor == b.Actor && a.HLCPhysicalMS == b.HLCPhysicalMS &&
		a.HLCCounter == b.HLCCounter && a.CreatedAt == b.CreatedAt &&
		bytes.Equal(a.Payload, b.Payload)
}

type preparedRelayResetKey struct{}

type preparedRelayReset struct {
	pin        RootKeyPin
	digest     string
	events     []RemoteEvent
	provenance RootResetProvenance
}

// PrepareRelayReset validates the signed snapshot before entering the writer.
// Leave failures to InstallReset so its permission and error order is unchanged.
func PrepareRelayReset(ctx context.Context, readPin func(context.Context, string, string) (RootKeyPin, error), manifest RootResetManifest, snapshot RootResetSnapshot) context.Context {
	if ctx.Err() != nil || RootResetSnapshotBytes(snapshot) > MaxRelayEnvelopeBytes {
		return ctx
	}
	pin, err := readPin(ctx, manifest.ProjectUID, manifest.KeyID)
	if err != nil || VerifyRootResetManifest(pin, manifest, snapshot) != nil {
		return ctx
	}
	var fold lifecycleFold
	events, provenance, err := decodeRootResetPayload(pin, snapshot, &fold)
	if err != nil || ctx.Err() != nil {
		return ctx
	}
	ctx = withLifecycleFold(ctx, fold.events, fold.projection)
	return context.WithValue(ctx, preparedRelayResetKey{}, &preparedRelayReset{pin, manifest.SnapshotDigest, events, provenance})
}

// Called only after InstallReset has verified the manifest and its snapshot
// commitment with the current transaction's historical pin.
func verifiedResetPayload(ctx context.Context, pin RootKeyPin, digest string, snapshot RootResetSnapshot) ([]RemoteEvent, RootResetProvenance, error) {
	p, _ := ctx.Value(preparedRelayResetKey{}).(*preparedRelayReset)
	if p == nil || p.digest != digest || !reflect.DeepEqual(pin, p.pin) {
		return DecodeRootResetPayload(pin, snapshot)
	}
	// RetainPostCheckpointEvents appends to all four slices.
	provenance := p.provenance
	provenance.Keys = slices.Clip(provenance.Keys)
	provenance.Entities = slices.Clip(provenance.Entities)
	provenance.Receipts = slices.Clip(provenance.Receipts)
	return slices.Clip(p.events), provenance, nil
}

// PrepareRetainedResetFold predicts the local-only history restored after
// reset. Drive this read from the retained markers, not all project history.
// Additional moved or held envelopes make LifecycleFold fall back to replay.
func PrepareRetainedResetFold(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, projectID int64, scan func(*sql.Rows) ([]FoldEvent, error)) (context.Context, error) {
	// CROSS JOIN keeps SQLite's loop order on the project, marker range,
	// then the unique event UID. Keep the exact key and project checks too:
	// a nearby metadata key or a moved event must not enter the prediction.
	rows, err := q.QueryContext(ctx, `SELECT e.uid, e.origin_instance_uid, p.uid, e.issue_uid,
 e.related_issue_uid, e.type, e.actor, e.payload, e.hlc_physical_ms, e.hlc_counter, e.created_at
 FROM projects p CROSS JOIN meta m CROSS JOIN events e
 WHERE p.id=$1 AND m.key >= $2 || p.uid || '.' AND m.key < $2 || p.uid || 'z'
 AND m.value='local' AND e.uid=substr(m.key, length($2 || p.uid || '.')+1)
 AND e.project_id=p.id AND m.key=$2 || p.uid || '.' || e.uid
 ORDER BY e.id`, projectID, FederationAcknowledgedEventPrefix)
	if err != nil {
		// Speculative reads must not bypass the writer's retry policy.
		return ctx, ctx.Err()
	}
	events, err := scan(rows)
	if err != nil || len(events) == 0 {
		return ctx, ctx.Err()
	}
	return PrepareLifecycleFold(ctx, events)
}

// PrepareSnapshotDeletion predicts only the touched subjects. The writer
// still checks for replacement creations and determines scope from DELETE
// RETURNING, including the full-scope fallback for missing issue headers.
func PrepareSnapshotDeletion(ctx context.Context, tx *sql.Tx, projectID int64, origin string, snapshots []Event, read func(context.Context, *sql.Tx, int64, []string) ([]FoldEvent, error)) (context.Context, error) {
	remove := make(map[string]bool, len(snapshots))
	issues := map[string]struct{}{}
	for _, event := range snapshots {
		if event.Type != "issue.snapshot" || event.OriginInstanceUID != origin {
			continue
		}
		uid := EventIssueUID(event.IssueUID)
		if uid == "" {
			return ctx, nil
		}
		remove[event.UID] = true
		issues[uid] = struct{}{}
	}
	if len(issues) == 0 {
		return ctx, nil
	}
	events, err := read(ctx, tx, projectID, slices.Sorted(maps.Keys(issues)))
	if err != nil {
		return ctx, ctx.Err()
	}
	events = slices.DeleteFunc(events, func(event FoldEvent) bool { return remove[event.UID] })
	return PrepareLifecycleFold(ctx, events)
}
