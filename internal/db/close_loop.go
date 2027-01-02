package db

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"slices"
	"strings"
	"time"

	"go.kenn.io/kata/internal/shortid"
)

// SuccessorUID ignores older evidence without a stable issue ID.
func SuccessorUID(payload []byte) string {
	var decoded struct {
		Evidence []Evidence `json:"evidence"`
	}
	if json.Unmarshal(payload, &decoded) != nil {
		return ""
	}
	for _, e := range decoded.Evidence {
		if (e.Type == "duplicate-of" || e.Type == "superseded-by") && e.IssueRef != "" {
			parsed, err := shortid.Parse(e.IssueRef)
			if err == nil {
				return parsed.ULID
			}
			break
		}
	}
	return ""
}

// FollowCloseSuccessors includes the last issue checked so a local close can guard its revision.
func FollowCloseSuccessors(origin Issue, target *Issue, next func(Issue) (*Issue, error)) ([]Issue, bool, error) {
	seen := map[int64]bool{}
	var path []Issue
	for current := target; current != nil && !seen[current.ID]; {
		if current.ID == origin.ID {
			return path, true, nil
		}
		seen[current.ID] = true
		path = append(path, *current)
		if !HasCloseSuccessor(*current) {
			break
		}
		var err error
		current, err = next(*current)
		if err != nil {
			return nil, false, err
		}
	}
	return path, false, nil
}

// HasCloseSuccessor reports whether the close reason names a successor.
func HasCloseSuccessor(i Issue) bool {
	return i.Status == "closed" && i.ClosedReason != nil && (*i.ClosedReason == "duplicate" || *i.ClosedReason == "superseded")
}

// ReopenCloseLoops breaks loops completed by newly accepted closes at the hub.
func ReopenCloseLoops(ctx context.Context, tx *sql.Tx, project Project, closes []FoldEvent,
	history func(context.Context, *sql.Tx, int64, []string) ([]FoldEvent, error),
	issue func(context.Context, string) (Issue, error),
	reopen func(context.Context, *sql.Tx, Issue, Project, string, *EventHLCTimestamp) (Event, error),
) ([]Event, error) {
	scan := WithoutIssueRegistries(WithAuthorizedProjects(ctx, nil))
	lookup := func(uid string) (*Issue, error) {
		if uid == "" {
			return nil, nil
		}
		i, err := issue(scan, uid)
		if errors.Is(err, ErrNotFound) {
			return nil, nil
		}
		return &i, err
	}
	clocks := make(map[int64]FoldClock)
	successor := func(i Issue, expected string) (*Issue, error) {
		events, err := history(scan, tx, i.ProjectID, []string{i.UID})
		if err != nil {
			return nil, err
		}
		folded := FoldEvents(events).Issues[i.UID]
		clocks[i.ID] = folded.StatusClock
		intent := folded.StatusIntentUID
		if expected != "" && intent != expected {
			return nil, nil
		}
		for _, e := range events {
			if e.UID == intent && e.Type == "issue.closed" {
				return lookup(SuccessorUID(e.Payload))
			}
		}
		return nil, nil
	}
	next := func(i Issue) (*Issue, error) { return successor(i, "") }
	var generated []Event
	for _, arrived := range closes {
		named, err := lookup(SuccessorUID(arrived.Payload))
		if err != nil {
			return nil, err
		}
		if named == nil || !HasCloseSuccessor(*named) {
			continue
		}
		origin, err := lookup(arrived.IssueUID)
		if err != nil {
			return nil, err
		}
		if origin == nil || origin.ProjectID != project.ID || !HasCloseSuccessor(*origin) {
			continue
		}
		target, err := successor(*origin, arrived.UID)
		if err != nil {
			return nil, err
		}
		path, loop, err := FollowCloseSuccessors(*origin, target, next)
		if err != nil {
			return nil, err
		}
		if !loop {
			continue
		}
		candidates := append(path, *origin)
		slices.SortFunc(candidates, func(a, b Issue) int {
			return cmp.Or(closeTime(b).Compare(closeTime(a)), strings.Compare(b.UID, a.UID))
		})
		for _, i := range candidates {
			// The push authorizes changes only in this project.
			if i.ProjectID != project.ID {
				continue
			}
			// Repair the folded status without overriding a later close still in transit.
			clock := clocks[i.ID]
			hlc := EventHLCTimestamp{PhysicalMS: clock.HLCPhysicalMS, Counter: clock.HLCCounter + 1}
			event, err := reopen(WithoutEventTeammate(ctx), tx, i, project, SystemActor, &hlc)
			if err != nil {
				return nil, err
			}
			generated = append(generated, event)
			break
		}
	}
	return generated, nil
}

func closeTime(i Issue) time.Time {
	if i.DeletedAt != nil || i.ClosedAt == nil {
		return time.Time{}
	}
	return *i.ClosedAt
}
