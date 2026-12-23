package jirasync

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"strings"
	"time"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/issuesync"
)

type option struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Status identifies a Jira workflow status and its broader category.
type Status struct {
	option
	Category struct {
		Key string `json:"key"`
	} `json:"statusCategory"`
}

func (s Status) closed() bool { return s.Category.Key == "done" }

func (a *Adapter) OpenStatus(_ context.Context, b db.IssueSyncBinding, _ time.Time) (issuesync.StatusRun, error) {
	return a.session(b)
}

func blocked(message string) error { return &issuesync.StatusError{Message: message, Blocked: true} }

func (s *session) read(ctx context.Context, id string) (Issue, issuesync.StatusObservation, error) {
	var row Issue
	var obs issuesync.StatusObservation
	if !projectSelector.MatchString(id) {
		return row, obs, blocked("invalid Jira issue key or ID")
	}
	if err := s.request(ctx, "GET", "/rest/api/2/issue/"+id+"?fields=project,status,updated", nil, &row, nil); err != nil {
		return row, obs, err
	}
	if row.Fields.Project.ID != s.cfg.ProjectID {
		return row, obs, blocked("Jira issue is outside the bound project")
	}
	if !numericID.MatchString(row.ID) || numericID.MatchString(id) && row.ID != id || !projectSelector.MatchString(row.Key) || row.Fields.Status.ID == "" || row.Fields.Status.Category.Key == "" {
		return row, obs, errors.New("invalid Jira issue observation")
	}
	updated, err := parseTime(row.Fields.Updated)
	if err != nil {
		return row, obs, err
	}
	obs = issuesync.StatusObservation{RawStatus: &row.Fields.Status.ID, Status: "open", Version: updated, Locator: row.ID}
	if row.Fields.Status.closed() {
		obs.Status = "closed"
		obs.ClosedReason = "done"
		obs.ClosedAt = &updated
	}
	return row, obs, nil
}

func (s *session) ReadStatus(ctx context.Context, m db.IssueStatusMapping) (issuesync.StatusObservation, error) {
	_, obs, err := s.read(ctx, strings.TrimPrefix(m.Mapping.ExternalID, "issue:"))
	return obs, err
}

type transition struct {
	ID     string `json:"id"`
	To     Status `json:"to"`
	Fields map[string]struct {
		Required bool           `json:"required"`
		Default  bool           `json:"hasDefaultValue"`
		Values   jsontext.Value `json:"allowedValues"`
	} `json:"fields"`
}

func (c Config) choose(moves []transition, closeIssue bool) (transition, error) {
	target := c.OpenStatusID
	if closeIssue {
		target = c.ClosedStatusID
	}
	var fallback transition
	for _, move := range moves {
		if move.ID == "" || move.To.ID == "" || move.To.Category.Key == "" || move.To.closed() != closeIssue {
			continue
		}
		if target != "" {
			if move.To.ID == target {
				return move, nil
			}
			continue
		}
		if closeIssue || move.To.Category.Key == "new" {
			return move, nil
		}
		if fallback.ID == "" {
			fallback = move
		}
	}
	if fallback.ID != "" {
		return fallback, nil
	}
	return transition{}, blocked("no matching Jira transition available, check workflow and Transition Issues permission")
}

func (s *session) WriteStatus(ctx context.Context, m db.IssueStatusMapping, desired string, admit func() error) (issuesync.StatusObservation, error) {
	if s.cfg.StatusSync != "two-way" || admit == nil || (desired != "open" && desired != "closed") {
		return issuesync.StatusObservation{}, errors.New("Jira transitions require two-way sync, admission and an open or closed target")
	}
	obs, err := s.ReadStatus(ctx, m)
	if err != nil || obs.Status == desired {
		return obs, err
	}
	path := "/rest/api/2/issue/" + obs.Locator + "/transitions"
	var list struct {
		Moves []transition `json:"transitions"`
	}
	if err := s.request(ctx, "GET", path+"?expand=transitions.fields", nil, &list, nil); err != nil {
		return issuesync.StatusObservation{}, err
	}
	move, err := s.cfg.choose(list.Moves, desired == "closed")
	if err != nil {
		return issuesync.StatusObservation{}, err
	}
	payload := map[string]any{"transition": map[string]string{"id": move.ID}}
	for key, f := range move.Fields {
		want := ""
		if key == "resolution" && desired == "closed" {
			want = s.cfg.Resolution
		}
		if want == "" && (!f.Required || f.Default) {
			continue
		}
		var choices []option
		if key != "resolution" || json.Unmarshal(f.Values, &choices) != nil {
			return issuesync.StatusObservation{}, blocked("Jira transition needs additional required fields")
		}
		id := ""
		if want != "" {
			id, _ = optionID(choices, want)
		} else if len(choices) == 1 {
			id = choices[0].ID
		}
		if id == "" {
			return issuesync.StatusObservation{}, blocked("Jira transition needs a resolution, choose an allowed one with --resolution")
		}
		payload["fields"] = map[string]any{"resolution": map[string]string{"id": id}}
	}
	if err := s.request(ctx, "POST", path, payload, nil, admit); err != nil {
		return issuesync.StatusObservation{}, err
	}
	after, err := s.ReadStatus(ctx, m)
	if err != nil {
		return after, &issuesync.StatusError{Message: "could not verify Jira transition", Ambiguous: true, Cause: err}
	}
	if after.Status != desired {
		return issuesync.StatusObservation{}, &issuesync.StatusError{Message: "Jira transition has not reached the requested state", Ambiguous: true}
	}
	return after, nil
}
