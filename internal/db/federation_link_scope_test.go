package db

import (
	"context"
	"encoding/json/jsontext"
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func scopeEvent(uid, issueUID, kind, payload string) FoldEvent {
	return FoldEvent{UID: uid, OriginInstanceUID: "origin", ProjectUID: "project", IssueUID: issueUID, Type: kind, Actor: "writer", Payload: jsontext.Value(payload), HLCPhysicalMS: 1}
}

func TestFederationLinkScopeFor(t *testing.T) {
	cases := []struct {
		name     string
		events   []FoldEvent
		subjects []string
		covered  []FoldLinkKey
		outside  []FoldLinkKey
	}{
		{
			name:     "a link covers every link of its issue",
			events:   []FoldEvent{scopeEvent("e1", "a", "issue.linked", `{"from_uid":"a","to_uid":"b","type":"blocks"}`)},
			subjects: []string{"a"},
			covered:  []FoldLinkKey{{FromUID: "a", ToUID: "b", Type: "blocks"}, {FromUID: "c", ToUID: "a", Type: "related"}, {FromUID: "a", ToUID: "p", Type: "parent"}},
			outside:  []FoldLinkKey{{FromUID: "b", ToUID: "c", Type: "blocks"}, {FromUID: "c", ToUID: "a", Type: "parent"}},
		},
		{
			name:     "a parent link filed under the parent names its child",
			events:   []FoldEvent{scopeEvent("e1", "p", "issue.linked", `{"from_uid":"c","to_uid":"p","type":"parent"}`)},
			subjects: []string{"c", "p"},
			covered:  []FoldLinkKey{{FromUID: "c", ToUID: "p", Type: "parent"}, {FromUID: "c", ToUID: "old", Type: "parent"}},
		},
		{
			name:     "a parent change covers the child's other parents",
			events:   []FoldEvent{scopeEvent("e1", "c", "issue.links_changed", `{"issue_uid":"c","parent_set_uid":"p"}`)},
			subjects: []string{"c"},
			covered:  []FoldLinkKey{{FromUID: "c", ToUID: "old", Type: "parent"}},
			outside:  []FoldLinkKey{{FromUID: "x", ToUID: "p", Type: "parent"}},
		},
		{
			name: "a move covers its issue and the child its snapshot names",
			events: []FoldEvent{scopeEvent("e1", "a", "issue.moved",
				`{"issue_uid":"a","to_project_uid":"project","snapshot":{"uid":"a","title":"t","links":[{"type":"parent","incoming":true,"to_issue_uid":"c"}]}}`)},
			subjects: []string{"a", "c"},
			covered:  []FoldLinkKey{{FromUID: "x", ToUID: "a", Type: "related"}, {FromUID: "c", ToUID: "a", Type: "parent"}, {FromUID: "c", ToUID: "old", Type: "parent"}},
			outside:  []FoldLinkKey{{FromUID: "d", ToUID: "a", Type: "parent"}},
		},
		{
			name:     "an event that changes no link adds nothing",
			events:   []FoldEvent{scopeEvent("e1", "a", "issue.updated", `{"issue_uid":"a","title":"t"}`)},
			subjects: nil,
			outside:  []FoldLinkKey{{FromUID: "a", ToUID: "b", Type: "blocks"}},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			scope, ok := FederationLinkScopeFor(c.events)
			require.True(t, ok)
			assert.Equal(t, c.subjects, scope.Subjects())
			for _, key := range c.covered {
				assert.True(t, scope.Covers(key), "%v", key)
			}
			for _, key := range c.outside {
				assert.False(t, scope.Covers(key), "%v", key)
			}
		})
	}
	// An author rewrite and a link event with no issue can change links the
	// scope cannot name.
	for _, event := range []FoldEvent{
		scopeEvent("e1", "", "project.author_rewritten", `{"from":"x","to":"y"}`),
		scopeEvent("e1", "", "issue.linked", `{"from_uid":"a","to_uid":"b","type":"blocks"}`),
	} {
		_, ok := FederationLinkScopeFor([]FoldEvent{event})
		assert.False(t, ok, event.Type)
	}
}

// scopeHistory serves stored events the way a store does: by the issue an
// event is filed under or names.
type scopeHistory struct {
	events []FoldEvent
	names  map[string][]string // event UID to the issues it names
	asked  [][]string
}

func (h *scopeHistory) SubjectEvents(_ context.Context, issueUIDs []string) ([]FoldEvent, error) {
	h.asked = append(h.asked, issueUIDs)
	var out []FoldEvent
	for _, event := range h.events {
		if !FederationEventAffectsLinks(event.Type) || event.Type == "project.author_rewritten" {
			continue
		}
		named := slices.ContainsFunc(h.names[event.UID], func(uid string) bool { return slices.Contains(issueUIDs, uid) })
		if slices.Contains(issueUIDs, event.IssueUID) || named {
			out = append(out, event)
		}
	}
	return out, nil
}

func (h *scopeHistory) IdentityEvents(_ context.Context, issueUIDs []string) ([]FoldEvent, error) {
	var out []FoldEvent
	for _, event := range h.events {
		if slices.Contains(issueUIDs, event.IssueUID) && slices.Contains([]string{"issue.created", "issue.snapshot", "issue.moved"}, event.Type) {
			out = append(out, event)
		}
	}
	return out, nil
}

func (h *scopeHistory) AuthorRewrites(context.Context) ([]FoldEvent, error) {
	var out []FoldEvent
	for _, event := range h.events {
		if event.Type == "project.author_rewritten" {
			out = append(out, event)
		}
	}
	return out, nil
}

// A parent that arrives after its child's link is the only event of the push,
// and names the child nowhere. The replay must still reach the child's link,
// the creation of the link's other end, and the group's author rewrites, and
// must leave unrelated history out.
func TestScopedFederationLinkEventsReachTheChildOfAnArrivingParent(t *testing.T) {
	document := func(uid string) string {
		return fmt.Sprintf(`{"uid":%q,"title":"t","author":"writer","links":[]}`, uid)
	}
	history := &scopeHistory{
		events: []FoldEvent{
			scopeEvent("e1", "child", "issue.created", document("child")),
			scopeEvent("e2", "child", "issue.linked", `{"from_uid":"child","to_uid":"parent","type":"parent"}`),
			scopeEvent("e3", "child", "issue.linked", `{"from_uid":"child","to_uid":"peer","type":"blocks"}`),
			scopeEvent("e4", "peer", "issue.created", document("peer")),
			scopeEvent("e5", "other", "issue.created", document("other")),
			scopeEvent("e6", "other", "issue.linked", `{"from_uid":"other","to_uid":"peer","type":"blocks"}`),
			scopeEvent("e7", "", "project.author_rewritten", `{"from":"writer","to":"editor"}`),
			scopeEvent("e8", "parent", "issue.created", document("parent")),
		},
		names: map[string][]string{"e2": {"child", "parent"}, "e3": {"child", "peer"}, "e6": {"other", "peer"}},
	}
	scope, ok := FederationLinkScopeFor(history.events[7:])
	require.True(t, ok)
	events, err := ScopedFederationLinkEvents(t.Context(), scope, history)
	require.NoError(t, err)
	var uids []string
	for _, event := range events {
		uids = append(uids, event.UID)
	}
	slices.Sort(uids)
	assert.Equal(t, []string{"e1", "e2", "e3", "e4", "e7", "e8"}, uids)
	assert.Equal(t, [][]string{{"parent"}, {"child"}}, history.asked)
	assert.Equal(t, []string{"child", "parent"}, scope.Subjects())
	projection := FoldEvents(events)
	scope.RestrictLinks(&projection)
	assert.True(t, projection.Links[FoldLinkKey{FromUID: "child", ToUID: "parent", Type: "parent"}].Present)
	assert.Equal(t, "editor", projection.Links[FoldLinkKey{FromUID: "child", ToUID: "peer", Type: "blocks"}].Author)
}

// A move that brings an issue into the group names no child, but it can make a
// stored parent link storable. The replay must reach the child that claims it.
func TestScopedFederationLinkEventsReachTheChildOfAMovedInParent(t *testing.T) {
	history := &scopeHistory{
		events: []FoldEvent{
			scopeEvent("e1", "child", "issue.created", `{"uid":"child","title":"t","author":"writer","links":[]}`),
			scopeEvent("e2", "child", "issue.linked", `{"from_uid":"child","to_uid":"parent","type":"parent"}`),
			scopeEvent("e3", "parent", "issue.moved", `{"issue_uid":"parent","to_project_uid":"project","snapshot":{"uid":"parent","title":"t","author":"writer"}}`),
		},
		names: map[string][]string{"e2": {"child", "parent"}},
	}
	scope, ok := FederationLinkScopeFor(history.events[2:])
	require.True(t, ok)
	events, err := ScopedFederationLinkEvents(t.Context(), scope, history)
	require.NoError(t, err)
	assert.Equal(t, []string{"child", "parent"}, scope.Subjects())
	projection := FoldEvents(events)
	scope.RestrictLinks(&projection)
	assert.True(t, projection.Links[FoldLinkKey{FromUID: "child", ToUID: "parent", Type: "parent"}].Present)
}

// parentGraph is a stored parent graph: child to parent.
type parentGraph map[string]string

func (g parentGraph) Parent(_ context.Context, child string) (string, bool, error) {
	parent, ok := g[child]
	return parent, ok, nil
}

func (g parentGraph) Children(_ context.Context, parents []string) ([]string, error) {
	var out []string
	for child, parent := range g {
		if slices.Contains(parents, parent) {
			out = append(out, child)
		}
	}
	return out, nil
}

func TestValidateFederatedParentChains(t *testing.T) {
	chain := func(length int) parentGraph {
		graph := parentGraph{}
		for i := 1; i < length; i++ {
			graph[fmt.Sprintf("n%d", i)] = fmt.Sprintf("n%d", i-1)
		}
		return graph
	}
	ctx := t.Context()
	require.NoError(t, ValidateFederatedParentChains(ctx, parentGraph{"c": "p", "p": "g"}, []string{"c"}))

	err := ValidateFederatedParentChains(ctx, parentGraph{"a": "b", "b": "c", "c": "a"}, []string{"a"})
	require.ErrorIs(t, err, ErrParentCycle)
	require.ErrorIs(t, err, ErrFederationIngestValidation)

	// n0 is the root; the last issue of a chain of MaxParentDepth issues has
	// MaxParentDepth-1 ancestors, which is the most the rule allows.
	deepest := fmt.Sprintf("n%d", MaxParentDepth-1)
	require.NoError(t, ValidateFederatedParentChains(ctx, chain(MaxParentDepth), []string{deepest}))
	tooDeep := chain(MaxParentDepth + 1)
	require.ErrorIs(t, ValidateFederatedParentChains(ctx, tooDeep, []string{fmt.Sprintf("n%d", MaxParentDepth)}), ErrFederationIngestValidation)
	// Reparenting an issue near the root pushes its descendants past the limit.
	require.ErrorIs(t, ValidateFederatedParentChains(ctx, tooDeep, []string{"n1"}), ErrFederationIngestValidation)
	require.NoError(t, ValidateFederatedParentChains(ctx, chain(MaxParentDepth), []string{"n1"}))
}

// countedGraph counts the stored reads a parent graph check makes.
type countedGraph struct {
	parentGraph
	reads int
}

func (g *countedGraph) Parent(ctx context.Context, child string) (string, bool, error) {
	g.reads++
	return g.parentGraph.Parent(ctx, child)
}

func (g *countedGraph) Children(ctx context.Context, parents []string) ([]string, error) {
	g.reads++
	return g.parentGraph.Children(ctx, parents)
}

// One push can link a whole new chain. Each of its issues is a reparented
// child, and checking each one from scratch would read the chain once per
// issue.
func TestValidateFederatedParentChainsReadsALongChainOnce(t *testing.T) {
	const length = 500
	graph := &countedGraph{parentGraph: parentGraph{}}
	var children []string
	for i := length - 1; i > 0; i-- {
		child := fmt.Sprintf("n%03d", i)
		graph.parentGraph[child] = fmt.Sprintf("n%03d", i-1)
		children = append(children, child)
	}
	require.NoError(t, ValidateFederatedParentChains(t.Context(), graph, children))
	require.Less(t, graph.reads, 3*length, "reads must grow with the chain, not with its square")

	// A cycle that an earlier child's chain runs into is still found.
	looped := parentGraph{"a": "b", "b": "c", "c": "b", "d": "a"}
	require.ErrorIs(t, ValidateFederatedParentChains(t.Context(), looped, []string{"d", "a"}), ErrParentCycle)
	// A subtree checked under one child is not skipped for a child outside it.
	deep := parentGraph{}
	for i := 1; i <= MaxParentDepth; i++ {
		deep[fmt.Sprintf("n%d", i)] = fmt.Sprintf("n%d", i-1)
	}
	deep["side"] = "n0"
	require.ErrorIs(t, ValidateFederatedParentChains(t.Context(), deep, []string{"side", "n1"}), ErrFederationIngestValidation)
	delete(deep, fmt.Sprintf("n%d", MaxParentDepth))
	require.NoError(t, ValidateFederatedParentChains(t.Context(), deep, []string{"side", "n1", "n2"}))
}
