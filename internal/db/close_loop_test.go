package db

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReopenCloseLoops(t *testing.T) {
	uid := func(i int) string { return fmt.Sprintf("%026d", i) }
	for _, tc := range []struct {
		name           string
		closes, pushed int
		loopProject    int64
		want           []string
	}{
		{"forward", 999, 999, 0, nil},
		{"reverse", 999, 999, 0, nil},
		{"stored", 999, 2, 0, nil},
		{"loop", 3, 3, 1, []string{uid(2)}},
		{"foreign loop", 3, 1, 2, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reason := "duplicate"
			issues := map[string]Issue{uid(0): {UID: uid(0), ProjectID: 1, Status: "open"}}
			events := map[string]FoldEvent{}
			var push []FoldEvent
			// Count down so the leading task wins the tie if it is mistaken for part of the loop.
			for i := tc.closes; i > 0; i-- {
				id, target, project := uid(i), uid(i-1), int64(1)
				if tc.loopProject != 0 && i <= 2 {
					project, target = tc.loopProject, uid(3-i)
				}
				issues[id] = Issue{ID: int64(i), UID: id, ProjectID: project, Status: "closed", ClosedReason: &reason}
				payload := fmt.Sprintf(`{"reason":"duplicate","evidence":[{"type":"duplicate-of","issue_ref":%q}]}`, target)
				events[id] = FoldEvent{UID: "close-" + id, IssueUID: id, Type: "issue.closed", HLCPhysicalMS: 1, Payload: []byte(payload)}
				push = append(push, events[id])
			}
			if tc.name == "reverse" {
				slices.Reverse(push)
			}
			seen := map[string]bool{}
			reads := 0
			history := func(_ context.Context, _ *sql.Tx, project int64, ids []string) ([]FoldEvent, error) {
				reads++
				var result []FoldEvent
				for _, id := range ids {
					require.Equal(t, issues[id].ProjectID, project)
					require.False(t, seen[id], id)
					seen[id] = true
					result = append(result, events[id])
				}
				return result, nil
			}
			lookups := map[string]int{}
			lookup := func(_ context.Context, id string) (Issue, error) {
				lookups[id]++
				return issues[id], nil
			}
			var reopened []string
			reopen := func(_ context.Context, _ *sql.Tx, i Issue, _ Project, _ string, _ *EventHLCTimestamp) (Event, error) {
				reopened = append(reopened, i.UID)
				return Event{}, nil
			}
			_, err := ReopenCloseLoops(t.Context(), nil, Project{ID: 1}, push[:tc.pushed], nil, history, lookup, reopen)
			require.NoError(t, err)
			require.Equal(t, tc.want, reopened)
			require.Len(t, seen, tc.closes)
			if tc.pushed == tc.closes {
				require.Equal(t, 1, reads)
			}
			for id, count := range lookups {
				require.LessOrEqual(t, count, 5, id)
			}
		})
	}
}
