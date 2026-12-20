package db

import (
	"cmp"
	"encoding/json/v2"
	"slices"
)

// FederationLinkOperation identifies one write within its source event.
// A move's embedded links are candidates for a baseline. Keep the original
// clock until replay has decided whether to seed that snapshot.
type FederationLinkOperation struct {
	ProjectUID     string
	SourceIssueUID string
	Ordinal        int
	MoveSnapshot   bool
	Key            FoldLinkKey
	State          FoldElementState
}

// FederationLinkOperations preserves every write, including repeated operations
// on a single edge. Parent replacement tombstones are derived during replay.
func FederationLinkOperations(event FoldEvent) []FederationLinkOperation {
	var ops []FederationLinkOperation
	write := linkWriter(func(from, to, typ string, present bool, clock FoldClock, author, createdAt string) {
		if typ == "related" && from > to {
			from, to = to, from
		}
		ops = append(ops, FederationLinkOperation{
			ProjectUID: event.ProjectUID, SourceIssueUID: event.IssueUID,
			Ordinal: len(ops), MoveSnapshot: event.Type == "issue.moved",
			Key:   FoldLinkKey{FromUID: from, ToUID: to, Type: typ},
			State: FoldElementState{Clock: clock, Present: present, Author: author, CreatedAt: createdAt},
		})
	})
	switch event.Type {
	case "issue.created", "issue.snapshot", "issue.moved":
		if event.IssueUID == "" {
			return nil
		}
		raw := event.Payload
		if event.Type == "issue.moved" {
			raw = PayloadMap(raw)["snapshot"]
		}
		var doc IssueDocumentPayload
		_ = json.Unmarshal(raw, &doc)
		write.document(event, doc.Links)
	case "issue.linked", "issue.unlinked":
		write.single(event, PayloadMap(event.Payload), event.Type == "issue.linked")
	case "issue.links_changed":
		if event.IssueUID != "" {
			write.changed(event, PayloadMap(event.Payload))
		}
	}
	return ops
}

// ReplayFederationLinks folds eligible operations for complete edge histories
// (all alternatives for each selected parent child). Filter relay additions
// before replay. Ordinary edges need no context. For move baselines, supply
// every creation, snapshot and move for the source issue, even empty snapshots.
// For rewrites, also supply the rewrites and that history for each FromUID.
func ReplayFederationLinks(ops []FederationLinkOperation, contextEvents []FoldEvent) map[FoldLinkKey]FoldElementState {
	p := FoldProjection{Links: map[FoldLinkKey]FoldElementState{}, Issues: map[string]FoldIssue{}}
	ordered := slices.Clone(ops)
	slices.SortFunc(ordered, func(a, b FederationLinkOperation) int {
		return cmp.Or(compareClock(a.State.Clock, b.State.Clock), cmp.Compare(a.Ordinal, b.Ordinal))
	})
	ordered = slices.Compact(ordered)
	context := slices.Clone(contextEvents)
	slices.SortStableFunc(context, func(a, b FoldEvent) int {
		return compareClock(clockOf(a), clockOf(b))
	})
	moves := make(map[string][]FederationLinkOperation)
	for _, op := range ordered {
		if op.MoveSnapshot {
			uid := op.State.Clock.EventUID
			moves[uid] = append(moves[uid], op)
		}
	}
	seedMoveSnapshots(context, func(snapshot FoldEvent) {
		p.Issues[snapshot.IssueUID] = FoldIssue{ProjectUID: snapshot.ProjectUID}
		for _, op := range moves[snapshot.UID] {
			op.State.Clock = clockOf(snapshot)
			op.apply(&p)
		}
	})
	for _, event := range context {
		for len(ordered) > 0 && compareClock(ordered[0].State.Clock, clockOf(event)) < 0 {
			if !ordered[0].MoveSnapshot {
				ordered[0].apply(&p)
			}
			ordered = ordered[1:]
		}
		switch event.Type {
		case "issue.created", "issue.snapshot":
			if event.IssueUID != "" {
				p.Issues[event.IssueUID] = FoldIssue{ProjectUID: event.ProjectUID}
			}
		case "issue.moved":
			p.applyMoved(event, PayloadMap(event.Payload))
		case "project.author_rewritten":
			p.applyAuthorRewritten(event, PayloadMap(event.Payload))
		}
	}
	for _, op := range ordered {
		if !op.MoveSnapshot {
			op.apply(&p)
		}
	}
	return p.Links
}

func (op FederationLinkOperation) apply(p *FoldProjection) {
	key, state := op.Key, op.State
	p.setLink(key.FromUID, key.ToUID, key.Type, state.Present, state.Clock, state.Author, state.CreatedAt)
}

// PendingFederationLinks groups live edges by unresolved endpoint. Callers
// replace pending rows for the entire replay scope, including removed edges.
func PendingFederationLinks(links map[FoldLinkKey]FoldElementState, resolved func(string) bool) map[string][]FoldLinkKey {
	pending := map[string][]FoldLinkKey{}
	projection := FoldProjection{Links: links}
	for _, edge := range projection.PresentLinks() {
		key := edge.Key
		if !resolved(key.FromUID) {
			pending[key.FromUID] = append(pending[key.FromUID], key)
		}
		if key.ToUID != key.FromUID && !resolved(key.ToUID) {
			pending[key.ToUID] = append(pending[key.ToUID], key)
		}
	}
	return pending
}
