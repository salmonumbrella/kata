package db

import (
	"maps"
	"slices"

	"go.kenn.io/kata/internal/uid"
)

// FederationParentScope returns the children whose entire parent history must
// be replayed. An empty scope requests the ordinary group fold. Fold each
// operation in isolation so a later replacement cannot hide a mixed batch.
func FederationParentScope(fresh []FoldEvent) []string {
	children := map[string]struct{}{}
	for _, event := range fresh {
		if !FederationEventAffectsLinks(event.Type) {
			continue
		}
		switch event.Type {
		case "issue.linked", "issue.unlinked", "issue.links_changed":
		default:
			return nil
		}
		links := FoldEvents([]FoldEvent{event}).Links
		if len(links) == 0 {
			return nil
		}
		for key := range links {
			if key.Type != "parent" || !uid.Valid(key.FromUID) || key.ToUID == "" ||
				(key.FromUID != event.IssueUID && key.FromUID != event.RelatedIssueUID) {
				return nil
			}
			children[key.FromUID] = struct{}{}
			// Bound the number of children in the header lookup.
			if len(children) > 8 {
				return nil
			}
		}
	}
	return slices.Sorted(maps.Keys(children))
}
