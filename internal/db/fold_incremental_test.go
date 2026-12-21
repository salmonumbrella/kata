package db

import (
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestContinueIssueFoldRestart(t *testing.T) {
	events := []FoldEvent{
		testEvent("issue.created", 1, `{"title":"first","status":"open","labels":["old"],"metadata":{"a":1,"b":2}}`),
		testEvent("issue.closed", 2, `{"reason":"done"}`),
		testEvent("issue.commented", 3, `{"comment_uid":"c","author":"writer","body":"first"}`),
		testEvent("issue.metadata_updated", 4, `{"diff":{"a":{"from":1,"to":null},"missing":{"to":null}}}`),
		testEvent("issue.unlabeled", 5, `{"label":"old"}`),
		testEvent("issue.comment_edited", 6, `{"comment_uid":"c","body":"second"}`),
		testEvent("issue.updated", 7, `{"title":"second"}`),
	}
	var state IssueFoldState
	for i, event := range events {
		next, ok := ContinueIssueFold(state, []FoldEvent{event})
		require.True(t, ok)
		raw, err := json.Marshal(next)
		require.NoError(t, err)
		state = IssueFoldState{}
		require.NoError(t, json.Unmarshal(raw, &state))
		require.Equal(t, FoldEvents(events[:i+1]), state.Projection())
		require.Equal(t, clockOf(event), state.Highest)
	}
	for _, key := range []string{"a", "missing"} {
		require.Equal(t, FoldElementState{Clock: clockOf(events[3])}, state.MetadataKeys[key])
	}
	require.Equal(t, FoldElementState{Present: true, Clock: clockOf(events[0])}, state.MetadataKeys["b"])
}

func TestContinueIssueFoldFullClock(t *testing.T) {
	base := testEvent("issue.snapshot", 1, `{"title":"base"}`)
	a := testEvent("issue.updated", 1, `{"title":"a"}`)
	a.UID = "later"
	b := a
	b.OriginInstanceUID, b.UID = "spoke-b", "before"
	c := b
	c.HLCCounter, c.OriginInstanceUID, c.UID = 1, "spoke-a", "counter"
	state, ok := ContinueIssueFold(IssueFoldState{}, []FoldEvent{base})
	require.True(t, ok)
	state, ok = ContinueIssueFold(state, []FoldEvent{c, b, a})
	require.True(t, ok)
	require.Equal(t, clockOf(c), state.Highest)
	require.Equal(t, FoldEvents([]FoldEvent{base, a, b, c}), state.Projection())

	other := testEvent("issue.updated", 3, `{}`)
	other.IssueUID = "other"
	for _, bad := range []FoldEvent{a, b, c, other, testEvent("issue.moved", 3, `{}`), testEvent("project.author_rewritten", 3, `{}`), testEvent("issue.unknown", 3, `{}`)} {
		_, ok = ContinueIssueFold(state, []FoldEvent{testEvent("issue.labeled", 2, `{"label":"new"}`), bad})
		require.False(t, ok)
		require.Empty(t, state.Projection().Labels)
	}
}

func TestContinueIssueFoldAfterClaim(t *testing.T) {
	events := []FoldEvent{
		testEvent("issue.created", 1, `{"title":"first","status":"open"}`),
		testEvent("claim.acquired", 2, `{}`),
		testEvent("issue.updated", 3, `{"title":"second"}`),
		testEvent("issue.updated", 4, `{"body":"third"}`),
	}
	state, ok := ContinueIssueFold(IssueFoldState{}, events[:2])
	require.True(t, ok)
	require.Equal(t, clockOf(events[1]), state.Highest)
	for i := 2; i < len(events); i++ {
		state, ok = ContinueIssueFold(state, events[i:i+1])
		require.True(t, ok)
		require.Equal(t, FoldEvents(events[:i+1]), state.Projection())
	}
}

func TestContinueIssueFoldRetainsCommentConflict(t *testing.T) {
	events := []FoldEvent{
		testEvent("issue.created", 1, `{"title":"first"}`),
		testEvent("issue.commented", 2, `{"comment_uid":"c","author":"writer","body":"original"}`),
		testEvent("issue.commented", 3, `{"comment_uid":"c","author":"writer","body":"conflict"}`),
	}
	state, ok := ContinueIssueFold(IssueFoldState{}, events[:2])
	require.True(t, ok)
	state, ok = ContinueIssueFold(state, events[2:])
	require.True(t, ok)
	replay := FoldEvents(events)
	require.NotEmpty(t, replay.Warnings)
	require.Equal(t, replay, state.Projection())
}
