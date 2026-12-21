package db

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"slices"
)

// IssueFoldState checkpoints one issue's projection. Labels and metadata
// retain removal clocks. Comments include edits awaiting their original.
// Link reconciliation needs other issues and remains a separate store fold.
type IssueFoldState struct {
	Warnings     []string `json:",omitempty"`
	Issue        FoldIssue
	Highest      FoldClock
	Metadata     jsontext.Value `json:",omitzero"`
	MetadataKeys map[string]FoldElementState
	Comments     map[string]FoldComment
	Labels       map[FoldLabelKey]FoldElementState `json:"-"`
}

// FoldIssue omits status provenance from public snapshots. Preserve it in
// private checkpoints, and encode label keys relative to this issue.
type issueFoldFields IssueFoldState

type issueFoldCheckpoint struct {
	Fields          issueFoldFields
	StatusIntentUID string
	StatusClock     FoldClock
	Labels          map[string]FoldElementState
}

// MarshalJSON includes the status writer and encodes labels relative to the issue.
func (s IssueFoldState) MarshalJSON() ([]byte, error) {
	wire := issueFoldCheckpoint{
		Fields:          issueFoldFields(s),
		StatusIntentUID: s.Issue.StatusIntentUID,
		StatusClock:     s.Issue.StatusClock,
		Labels:          make(map[string]FoldElementState, len(s.Labels)),
	}
	for key, state := range s.Labels {
		wire.Labels[key.Label] = state
	}
	return json.Marshal(wire)
}

// UnmarshalJSON restores the status writer and issue-qualified label keys.
func (s *IssueFoldState) UnmarshalJSON(raw []byte) error {
	var wire issueFoldCheckpoint
	if err := json.Unmarshal(raw, &wire); err != nil {
		return err
	}
	*s = IssueFoldState(wire.Fields)
	s.Issue.StatusIntentUID = wire.StatusIntentUID
	s.Issue.StatusClock = wire.StatusClock
	s.Labels = make(map[FoldLabelKey]FoldElementState, len(wire.Labels))
	for label, state := range wire.Labels {
		s.Labels[FoldLabelKey{IssueUID: s.Issue.UID, Label: label}] = state
	}
	return nil
}

// Projection borrows the checkpoint's maps until the next continuation.
// It contains only the issue, its comments, labels and metadata.
func (s IssueFoldState) Projection() FoldProjection {
	p := FoldEvents(nil)
	if uid := s.Issue.UID; uid != "" {
		p.Warnings = s.Warnings
		p.Issues[uid] = s.Issue
		p.Comments = s.Comments
		p.Labels = s.Labels
		if len(s.Metadata) != 0 {
			p.IssueMetadata[uid] = s.Metadata
		}
	}
	return p
}

// ContinueIssueFold consumes state on success, reusing its maps. Supply the
// complete validated issue history for a zero state, otherwise only unseen
// events after a checkpoint the store has fenced against intervening writes.
// False leaves state untouched and requires the ordinary history fold.
func ContinueIssueFold(state IssueFoldState, events []FoldEvent) (IssueFoldState, bool) {
	ordered := slices.Clone(events)
	slices.SortFunc(ordered, func(a, b FoldEvent) int {
		return compareClock(clockOf(a), clockOf(b))
	})
	if len(ordered) == 0 {
		return state, false
	}
	uid, project := state.Issue.UID, state.Issue.ProjectUID
	if uid == "" {
		first := ordered[0]
		if first.Type != "issue.created" && first.Type != "issue.snapshot" {
			return state, false
		}
		uid, project = first.IssueUID, first.ProjectUID
	} else if state.Highest.EventUID == "" || state.MetadataKeys == nil || state.Comments == nil || state.Labels == nil {
		return state, false
	}
	highest := state.Highest
	for _, e := range ordered {
		if uid == "" || project == "" || e.IssueUID != uid || e.ProjectUID != project ||
			e.UID == "" || !supportsIssueContinuation(e.Type) ||
			(highest.EventUID != "" && compareClock(clockOf(e), highest) <= 0) {
			return state, false
		}
		highest = clockOf(e)
	}

	if state.MetadataKeys == nil {
		state.MetadataKeys = make(map[string]FoldElementState)
	}
	p := state.Projection()
	for _, e := range ordered {
		p.apply(e)
		state.recordMetadataKeys(e, p.IssueMetadata[uid])
	}
	state.Warnings = p.Warnings
	state.Issue, state.Highest = p.Issues[uid], highest
	state.Comments, state.Labels = p.Comments, p.Labels
	state.Metadata = p.IssueMetadata[uid]
	return state, true
}

func supportsIssueContinuation(typ string) bool {
	switch typ {
	case "issue.created", "issue.snapshot", "issue.updated", RepeatedImportEventType,
		"issue.assigned", "issue.unassigned", "issue.assignment_renewed", "issue.assignment_expired",
		"issue.priority_set", "issue.priority_cleared", "issue.closed", "issue.reopened",
		"issue.soft_deleted", "issue.restored", "issue.commented", "issue.comment_edited",
		"issue.labeled", "issue.unlabeled", "issue.linked", "issue.unlinked", "issue.links_changed",
		"issue.metadata_updated",
		"claim.acquired", "claim.released", "claim.expired", "claim.force_released", "claim.violated":
		return true
	}
	return false
}

func (s IssueFoldState) recordMetadataKeys(e FoldEvent, current jsontext.Value) {
	clock := clockOf(e)
	switch e.Type {
	case "issue.metadata_updated":
		values := parseRawObject(current)
		for key := range parseRawObject(PayloadMap(e.Payload)["diff"]) {
			_, present := values[key]
			s.MetadataKeys[key] = FoldElementState{Present: present, Clock: clock}
		}
	case "issue.created", "issue.snapshot", RepeatedImportEventType:
		restated := e.Type == RepeatedImportEventType
		if !restated {
			if raw := PayloadMap(e.Payload)["metadata"]; len(raw) == 0 || string(raw) == "null" {
				return
			}
		}
		for key, state := range s.MetadataKeys {
			if state.Present && (!restated || !recurringMetadataKey(key)) {
				s.MetadataKeys[key] = FoldElementState{Clock: clock}
			}
		}
		for key := range parseRawObject(current) {
			if !restated || !recurringMetadataKey(key) {
				s.MetadataKeys[key] = FoldElementState{Present: true, Clock: clock}
			}
		}
	}
}
