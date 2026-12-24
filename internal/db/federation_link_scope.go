package db

import (
	"context"
	"encoding/json/jsontext"
	"fmt"
	"maps"
	"slices"
)

// FederationLinkScope names the issues whose links a batch of accepted events
// can change, so link reconciliation replays those issues' history instead of
// the whole binding group's.
//
// A link's folded state depends only on the events that write it, on every
// other parent change of the same child, on the creation, snapshot and move
// events of its two ends, and on the group's author rewrites. Each event that
// writes a link names both ends, as its own issue or in event_link_peers, so
// the history of a subject holds every write to a link the scope covers.
type FederationLinkScope struct {
	subjects map[string]struct{}
	arrivals map[string]struct{}
}

// NewFederationLinkScope returns a scope in which the given issues arrive.
func NewFederationLinkScope(arrivals ...string) *FederationLinkScope {
	scope := &FederationLinkScope{subjects: map[string]struct{}{}, arrivals: map[string]struct{}{}}
	scope.Arrive(arrivals...)
	return scope
}

// Arrive adds issues whose rows enter or leave the group: every link with one
// of them at either end can appear or vanish, and so can the parent link of
// each child that names one, which the replay finds through the child.
func (s *FederationLinkScope) Arrive(issueUIDs ...string) {
	for _, uid := range issueUIDs {
		if uid != "" {
			s.subjects[uid] = struct{}{}
			s.arrivals[uid] = struct{}{}
		}
	}
}

// FederationLinkScopeFor returns the scope of a batch. It reports false when
// the batch can change links the scope cannot name: an author rewrite restamps
// every link of its project. Callers then reconcile the whole group.
//
// A move is an arrival. It changes the project its issue resolves in and can
// drop the issue's earlier snapshots from the replay, and both reach only the
// links that name the issue.
func FederationLinkScopeFor(events []FoldEvent) (*FederationLinkScope, bool) {
	scope := NewFederationLinkScope()
	var links []FoldEvent
	for _, event := range events {
		if !FederationEventAffectsLinks(event.Type) {
			continue
		}
		if event.Type == "project.author_rewritten" || event.IssueUID == "" {
			return nil, false
		}
		scope.subjects[event.IssueUID] = struct{}{}
		if event.Type == "issue.created" || event.Type == "issue.snapshot" || event.Type == "issue.moved" {
			scope.arrivals[event.IssueUID] = struct{}{}
		}
		links = append(links, event)
	}
	for key := range FoldEvents(links).Links {
		// A parent change replaces the child's other parents, so the child's
		// whole parent history is in play even when the event is filed under
		// the parent.
		if !scope.Covers(key) {
			scope.subjects[key.FromUID] = struct{}{}
		}
	}
	return scope, true
}

// Subjects lists the issues whose links the scope reconciles.
func (s *FederationLinkScope) Subjects() []string {
	return slices.Sorted(maps.Keys(s.subjects))
}

// Covers reports whether the scoped replay holds every event that can change
// key: any link with a subject at either end, or a parent link whose child is
// a subject.
func (s *FederationLinkScope) Covers(key FoldLinkKey) bool {
	if _, ok := s.subjects[key.FromUID]; ok {
		return true
	}
	if key.Type == "parent" {
		return false
	}
	_, ok := s.subjects[key.ToUID]
	return ok
}

// claimedChildren adds, as subjects, the children whose parent link names an
// issue that arrived in the batch: the arrival can reveal that link, and the
// link is covered only through its child. It returns the subjects added.
func (s *FederationLinkScope) claimedChildren(events []FoldEvent) []string {
	var added []string
	for key := range FoldEvents(events).Links {
		if key.Type != "parent" {
			continue
		}
		if _, arrived := s.arrivals[key.ToUID]; !arrived {
			continue
		}
		if _, known := s.subjects[key.FromUID]; known {
			continue
		}
		s.subjects[key.FromUID] = struct{}{}
		added = append(added, key.FromUID)
	}
	slices.Sort(added)
	return added
}

// peers lists the issues other than subjects that events are filed under or
// write a link to.
func (s *FederationLinkScope) peers(events []FoldEvent) []string {
	peers := map[string]struct{}{}
	add := func(uid string) {
		if _, subject := s.subjects[uid]; !subject && uid != "" {
			peers[uid] = struct{}{}
		}
	}
	for _, event := range events {
		add(event.IssueUID)
	}
	for key := range FoldEvents(events).Links {
		add(key.FromUID)
		add(key.ToUID)
	}
	return slices.Sorted(maps.Keys(peers))
}

// FederationLinkHistory reads the stored events a scoped link replay needs.
// Every method returns only events the binding group's full link read would
// return, without applying a move baseline.
type FederationLinkHistory interface {
	// SubjectEvents returns the link-affecting events filed under one of the
	// issues or naming one in event_link_peers.
	SubjectEvents(ctx context.Context, issueUIDs []string) ([]FoldEvent, error)
	// IdentityEvents returns the creation, snapshot and move events of the
	// issues, which decide each one's move baseline and project.
	IdentityEvents(ctx context.Context, issueUIDs []string) ([]FoldEvent, error)
	// AuthorRewrites returns the group's author rewrite events.
	AuthorRewrites(ctx context.Context) ([]FoldEvent, error)
}

// ScopedFederationLinkEvents returns the events whose fold equals the binding
// group's full link fold on every link the scope covers. It widens the scope
// to children that claim an arriving issue as their parent.
func ScopedFederationLinkEvents(ctx context.Context, scope *FederationLinkScope, history FederationLinkHistory) ([]FoldEvent, error) {
	seen := map[string]struct{}{}
	var events []FoldEvent
	collect := func(batch []FoldEvent) {
		for _, event := range batch {
			if _, ok := seen[event.UID]; !ok {
				seen[event.UID] = struct{}{}
				events = append(events, event)
			}
		}
	}
	// An arrival adds its claiming children once; they add no arrivals.
	for frontier := scope.Subjects(); len(frontier) > 0; frontier = scope.claimedChildren(events) {
		batch, err := history.SubjectEvents(ctx, frontier)
		if err != nil {
			return nil, fmt.Errorf("read link history of touched issues: %w", err)
		}
		collect(batch)
	}
	if peers := scope.peers(events); len(peers) > 0 {
		batch, err := history.IdentityEvents(ctx, peers)
		if err != nil {
			return nil, fmt.Errorf("read link peer history: %w", err)
		}
		collect(batch)
	}
	rewrites, err := history.AuthorRewrites(ctx)
	if err != nil {
		return nil, fmt.Errorf("read author rewrites: %w", err)
	}
	collect(rewrites)
	return FederationMoveBaselineEvents(events), nil
}

// RestrictLinks drops every link the scope does not cover from projection.
func (s *FederationLinkScope) RestrictLinks(projection *FoldProjection) {
	for key := range projection.Links {
		if !s.Covers(key) {
			delete(projection.Links, key)
		}
	}
}

// FederatedParentGraph reads the stored parent links of a binding group.
type FederatedParentGraph interface {
	// Parent returns the parent of child, if it has one inside the group.
	Parent(ctx context.Context, childUID string) (string, bool, error)
	// Children returns the children, inside the group, of the given parents.
	Children(ctx context.Context, parentUIDs []string) ([]string, error)
}

// ValidateFederatedParentChains applies the group-wide parent graph rule to
// the stored chains through the given children: no cycle, and no issue with
// MaxParentDepth or more ancestors. A changed parent link lengthens only the
// chains of its child and that child's descendants.
//
// Each stored link is read at most twice however many children share a chain:
// ancestor counts are remembered, and a child that is a descendant of another
// child was already checked with that child's subtree.
func ValidateFederatedParentChains(ctx context.Context, graph FederatedParentGraph, children []string) error {
	tooDeep := fmt.Errorf("%w: parent chain exceeds depth limit %d", ErrFederationIngestValidation, MaxParentDepth)
	ancestors := map[string]int{}
	for _, child := range children {
		path := []string{child}
		onPath := map[string]struct{}{child: {}}
		above, known := ancestors[child]
		for current := child; !known; {
			parent, ok, err := graph.Parent(ctx, current)
			if err != nil {
				return err
			}
			if !ok {
				break
			}
			if _, cycle := onPath[parent]; cycle {
				return fmt.Errorf("%w: %w", ErrFederationIngestValidation, ErrParentCycle)
			}
			if len(path) == MaxParentDepth {
				return tooDeep
			}
			path = append(path, parent)
			onPath[parent] = struct{}{}
			current = parent
			above, known = ancestors[parent]
		}
		for i, issue := range slices.Backward(path) {
			ancestors[issue] = above + len(path) - 1 - i
		}
		if ancestors[child] >= MaxParentDepth {
			return tooDeep
		}
	}
	// A child with fewer ancestors cannot be a descendant of one with more, so
	// taking them in that order checks each subtree once.
	ordered := slices.Clone(children)
	slices.SortStableFunc(ordered, func(a, b string) int { return ancestors[a] - ancestors[b] })
	checked := map[string]struct{}{}
	for _, child := range ordered {
		if _, done := checked[child]; done {
			continue
		}
		checked[child] = struct{}{}
		level := []string{child}
		for depth := ancestors[child] + 1; ; depth++ {
			var err error
			level, err = graph.Children(ctx, level)
			if err != nil {
				return err
			}
			if len(level) == 0 {
				break
			}
			if depth >= MaxParentDepth {
				return tooDeep
			}
			for _, issue := range level {
				checked[issue] = struct{}{}
			}
		}
	}
	return nil
}

// FederationScopedLinkStore is one binding group's link storage as a scoped
// link replay reads and writes it. Row is the backend's stored link row.
type FederationScopedLinkStore[Row any] interface {
	FederationLinkHistory
	FederatedParentGraph
	// RelayFiltered removes the link additions a relay boundary keeps out of
	// the group.
	RelayFiltered(ctx context.Context, events []FoldEvent) ([]FoldEvent, error)
	// IssueIDs maps those of the issues that the group stores to their row IDs.
	IssueIDs(ctx context.Context, issueUIDs []string) (map[string]int64, error)
	// LinkRows returns the stored links the scope covers.
	LinkRows(ctx context.Context, scope *FederationLinkScope) (map[FoldLinkKey]Row, error)
	// WriteLinks writes the difference between the projection's links whose
	// two ends resolve and the stored rows it is given.
	WriteLinks(ctx context.Context, projection FoldProjection, issueIDs map[string]int64, existing map[FoldLinkKey]Row) error
}

// ReconcileFederationLinkScope reconciles the links the scope covers from the
// history of its issues alone. Rows outside the scope are neither read nor
// written. The accepted events must already be stored.
func ReconcileFederationLinkScope[Row any](ctx context.Context, scope *FederationLinkScope, store FederationScopedLinkStore[Row]) error {
	if len(scope.subjects) == 0 {
		return nil
	}
	if len(scope.arrivals) > 0 {
		// An arrival can also withdraw a claim. A creation that follows a move
		// replaces the move's snapshot as the issue's baseline, and the children
		// that snapshot claimed are then named by no event the replay reads.
		children, err := store.Children(ctx, slices.Sorted(maps.Keys(scope.arrivals)))
		if err != nil {
			return err
		}
		for _, child := range children {
			scope.subjects[child] = struct{}{}
		}
	}
	events, err := ScopedFederationLinkEvents(ctx, scope, store)
	if err != nil {
		return err
	}
	if events, err = store.RelayFiltered(ctx, events); err != nil {
		return err
	}
	projection := FoldEvents(events)
	scope.RestrictLinks(&projection)
	var endpoints []string
	for _, edge := range projection.PresentLinks() {
		endpoints = append(endpoints, edge.Key.FromUID, edge.Key.ToUID)
	}
	issueIDs, err := store.IssueIDs(ctx, endpoints)
	if err != nil {
		return err
	}
	existing, err := store.LinkRows(ctx, scope)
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
	if err := store.WriteLinks(ctx, projection, issueIDs, existing); err != nil {
		return err
	}
	return ValidateFederatedParentChains(ctx, store, reparented)
}

// FederationLinkScopeForRemote is FederationLinkScopeFor over pushed events.
func FederationLinkScopeForRemote(events []RemoteEvent) (*FederationLinkScope, bool) {
	folds := make([]FoldEvent, len(events))
	for i, event := range events {
		folds[i] = moveSnapshotFoldEvent(event)
	}
	return FederationLinkScopeFor(folds)
}

// FederationLinkScopeForStored is FederationLinkScopeFor over stored events.
func FederationLinkScopeForStored(events []Event) (*FederationLinkScope, bool) {
	folds := make([]FoldEvent, len(events))
	for i, event := range events {
		folds[i] = FoldEvent{
			UID: event.UID, OriginInstanceUID: event.OriginInstanceUID, ProjectUID: event.ProjectUID,
			IssueUID: EventIssueUID(event.IssueUID), Type: event.Type, Actor: event.Actor,
			Payload: jsontext.Value(event.Payload), HLCPhysicalMS: event.HLCPhysicalMS, HLCCounter: event.HLCCounter,
		}
	}
	return FederationLinkScopeFor(folds)
}
