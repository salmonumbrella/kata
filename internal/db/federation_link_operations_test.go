package db

import (
	"encoding/json/jsontext"
	"maps"
	"slices"
	"testing"
)

func linkOperationEvent(id, typ, issue, payload string) FoldEvent {
	return FoldEvent{
		UID: id, Type: typ, IssueUID: issue, ProjectUID: "project", Actor: "writer",
		OriginInstanceUID: "origin", HLCPhysicalMS: 42, Payload: jsontext.Value(payload),
	}
}

func TestFederationLinkOperations(t *testing.T) {
	event := linkOperationEvent("a", "issue.snapshot", "z", `{"links":[
		{"type":"parent","incoming":true,"to_issue_uid":"child","author":"old","created_at":"time"},
		{"type":"related","to_issue_uid":"b"},
		{"type":"related","to_issue_uid":"b"}]}`)
	ops := FederationLinkOperations(event)
	if len(ops) != 3 {
		t.Fatalf("operations = %+v", ops)
	}
	for i, op := range ops {
		if op.Ordinal != i || op.SourceIssueUID != "z" || op.ProjectUID != "project" || op.State.Clock != clockOf(event) {
			t.Fatalf("operation %d lost provenance: %+v", i, op)
		}
	}
	if ops[0].Key != (FoldLinkKey{"child", "z", "parent"}) || ops[0].State.Author != "old" || ops[0].State.CreatedAt != "time" ||
		ops[1].Key != (FoldLinkKey{"b", "z", "related"}) || ops[1].State.Author != "writer" {
		t.Fatalf("operations = %+v", ops)
	}
}

func TestReplayFederationLinks(t *testing.T) {
	create := linkOperationEvent("a", "issue.created", "c", `{"links":[{"type":"parent","to_issue_uid":"first"}]}`)
	change := linkOperationEvent("b", "issue.links_changed", "c", `{"parent_set_uid":"second","parent_removed_uid":"second",
		"blocks_added_uids":["b"],"blocks_removed_uids":["b"],"blocked_by_added_uids":["z"],
		"related_added_uids":["a"],"related_removed_uids":["a"]}`)
	remove := linkOperationEvent("c", "issue.unlinked", "c", `{"type":"blocks","from_uid":"c","to_uid":"z","link_from_uid":"z","link_to_uid":"c"}`)
	add := linkOperationEvent("0", "issue.linked", "c", `{"type":"blocks","from_uid":"z","to_uid":"c"}`)
	add.OriginInstanceUID = "other"
	late := remove
	late.UID, late.HLCCounter = "d", 1
	move := linkOperationEvent("m", "issue.moved", "c", `{"to_project_uid":"next","snapshot":{"links":[{"type":"parent","to_issue_uid":"base"}]}}`)
	rewrite := linkOperationEvent("s", "project.author_rewritten", "", `{"from":"writer","to":"changed"}`)
	rewrite.ProjectUID = "next"
	empty := linkOperationEvent("x", "issue.snapshot", "c", `{}`)
	for name, events := range map[string][]FoldEvent{
		"replacement and removal": {change, create, change},
		"clock ties":              {late, add, remove, change},
		"seed before edits":       {move, change, rewrite},
		"explicit baseline":       {empty, move, change},
		"rewrite after move":      {create, move, rewrite},
	} {
		t.Run(name, func(t *testing.T) {
			var ops []FederationLinkOperation
			var contextEvents []FoldEvent
			for _, event := range events {
				ops = append(ops, FederationLinkOperations(event)...)
				switch event.Type {
				case "issue.created", "issue.snapshot", "issue.moved", "project.author_rewritten":
					contextEvents = append(contextEvents, event)
				}
			}
			slices.Reverse(ops)
			got := ReplayFederationLinks(ops, contextEvents)
			if want := FoldEvents(events).Links; !maps.Equal(got, want) {
				t.Fatalf("got %+v, want %+v", got, want)
			}
		})
	}
}

func TestReplayFederationLinksWithoutContext(t *testing.T) {
	create := linkOperationEvent("a", "issue.created", "c", `{"links":[{"type":"parent","to_issue_uid":"first"}]}`)
	change := linkOperationEvent("b", "issue.links_changed", "c", `{"parent_set_uid":"second","parent_removed_uid":"second"}`)
	ops := append(FederationLinkOperations(change), FederationLinkOperations(create)...)
	got := ReplayFederationLinks(ops, nil)
	if len(got) != 2 {
		t.Fatalf("expected two tombstones, got %+v", got)
	}
	for _, parent := range []string{"first", "second"} {
		state, ok := got[FoldLinkKey{FromUID: "c", ToUID: parent, Type: "parent"}]
		if !ok || state.Present || state.Clock != clockOf(change) {
			t.Fatalf("parent %q after replacement and removal: %+v", parent, state)
		}
	}
}

func TestPendingFederationLinks(t *testing.T) {
	key := FoldLinkKey{"child", "parent", "parent"}
	links := map[FoldLinkKey]FoldElementState{
		key:                        {Present: true},
		{"child", "old", "parent"}: {},
	}
	known := map[string]bool{}
	resolve := func(uid string) bool { return known[uid] }
	got := PendingFederationLinks(links, resolve)
	if len(got) != 2 || !slices.Equal(got["child"], []FoldLinkKey{key}) || !slices.Equal(got["parent"], []FoldLinkKey{key}) {
		t.Fatalf("both endpoints missing: %v", got)
	}
	known["child"] = true
	if got := PendingFederationLinks(links, resolve); len(got) != 1 || len(got["parent"]) != 1 {
		t.Fatalf("one missing endpoint: %v", got)
	}
	known["parent"] = true
	if got := PendingFederationLinks(links, resolve); len(got) != 0 {
		t.Fatalf("resolved: %v", got)
	}
}
