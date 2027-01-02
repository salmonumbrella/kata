package db

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"maps"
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

// HasCloseSuccessor reports whether the close reason names a successor.
func HasCloseSuccessor(i Issue) bool {
	return i.Status == "closed" && i.ClosedReason != nil && (*i.ClosedReason == "duplicate" || *i.ClosedReason == "superseded")
}

// ReopenCloseLoops breaks loops completed by newly accepted closes at the hub.
func ReopenCloseLoops(ctx context.Context, tx *sql.Tx, project Project, closes []FoldEvent, history []RemoteEvent,
	read func(context.Context, *sql.Tx, int64, []string) ([]FoldEvent, error),
	issue func(context.Context, string) (Issue, error),
	reopen func(context.Context, *sql.Tx, Issue, Project, string, *EventHLCTimestamp) (Event, error),
) ([]Event, error) {
	scan := WithoutIssueRegistries(WithAuthorizedProjects(ctx, nil))
	lookup := func(uid string) (Issue, error) {
		if uid == "" {
			return Issue{}, nil
		}
		i, err := issue(scan, uid)
		if errors.Is(err, ErrNotFound) {
			return Issue{}, nil
		}
		return i, err
	}
	var starts []string
	batch := map[string]bool{}
	for _, e := range closes {
		named, err := lookup(SuccessorUID(e.Payload))
		if err != nil {
			return nil, err
		}
		if HasCloseSuccessor(named) {
			starts = append(starts, e.IssueUID)
			// Include the last close in a chain even when it points to an open task.
			if named.ProjectID == project.ID {
				batch[named.UID] = true
			}
		}
	}
	for _, e := range history {
		starts = append(starts, EventIssueUID(e.IssueUID))
	}
	var roots []Issue
	for _, id := range starts {
		i, err := lookup(id)
		if err != nil {
			return nil, err
		}
		if i.ProjectID == project.ID && HasCloseSuccessor(i) {
			roots = append(roots, i)
			batch[id] = true
		}
	}
	if len(roots) == 0 {
		return nil, nil
	}

	next := map[string]string{}
	clocks := map[string]FoldClock{}
	load := func(projectID int64, ids []string) error {
		events, err := read(scan, tx, projectID, ids)
		if err != nil {
			return err
		}
		folded := FoldEvents(events)
		for _, id := range ids {
			clocks[id] = folded.Issues[id].StatusClock
		}
		for _, e := range events {
			if e.Type == "issue.closed" && e.UID == folded.Issues[e.IssueUID].StatusIntentUID {
				next[e.IssueUID] = SuccessorUID(e.Payload)
			}
		}
		return nil
	}
	if err := load(project.ID, slices.Collect(maps.Keys(batch))); err != nil {
		return nil, err
	}

	// Each task has one successor and reopening only removes a link.
	walked := map[string]bool{}
	var generated []Event
	for _, current := range roots {
		var path []Issue
		for HasCloseSuccessor(current) && !walked[current.UID] {
			walked[current.UID] = true
			path = append(path, current)
			if _, ok := clocks[current.UID]; !ok {
				if err := load(current.ProjectID, []string{current.UID}); err != nil {
					return nil, err
				}
			}
			var err error
			current, err = lookup(next[current.UID])
			if err != nil {
				return nil, err
			}
		}
		start := slices.IndexFunc(path, func(i Issue) bool { return i.UID == current.UID })
		if start < 0 {
			continue
		}
		// The push authorizes changes only in this project.
		candidates := slices.DeleteFunc(path[start:], func(i Issue) bool { return i.ProjectID != project.ID })
		if len(candidates) == 0 {
			continue
		}
		i := slices.MaxFunc(candidates, func(a, b Issue) int {
			return cmp.Or(closeTime(a).Compare(closeTime(b)), strings.Compare(a.UID, b.UID))
		})
		// Repair the folded status without overriding a later close still in transit.
		clock := clocks[i.UID]
		hlc := EventHLCTimestamp{PhysicalMS: clock.HLCPhysicalMS, Counter: clock.HLCCounter + 1}
		event, err := reopen(WithoutEventTeammate(ctx), tx, i, project, SystemActor, &hlc)
		if err != nil {
			return nil, err
		}
		generated = append(generated, event)
	}
	return generated, nil
}

func closeTime(i Issue) time.Time {
	if i.DeletedAt != nil || i.ClosedAt == nil {
		return time.Time{}
	}
	return *i.ClosedAt
}
