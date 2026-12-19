package cron

import (
	"cmp"
	"slices"
	"strings"
	"time"
)

const occurrenceSlotLimit = 500

// OccurrenceWindow is half open. The store supplies one clock for the entire read.
type OccurrenceWindow struct {
	Since time.Time `json:"since"`
	Until time.Time `json:"until"`
	AsOf  time.Time `json:"as_of"`
}

// ParseOccurrenceWindow checks the client-supplied bounds without relying on
// the client's clock. The serving daemon fills in AsOf before the store read.
func ParseOccurrenceWindow(since, until string) (OccurrenceWindow, error) {
	start, okStart := occurrenceInstant(&since)
	end, okEnd := occurrenceInstant(&until)
	if !okStart || !okEnd {
		return OccurrenceWindow{}, invalid("since and until must both be RFC 3339 instants")
	}
	w := OccurrenceWindow{Since: start, Until: end}
	return w, w.validateBounds()
}

func (w OccurrenceWindow) validateBounds() error {
	if w.Since.IsZero() || w.Until.IsZero() || w.Since.UTC().Year() < 1 || w.Until.UTC().Year() > 9999 ||
		!w.Since.Before(w.Until) || w.Until.Sub(w.Since) > 24*time.Hour {
		return invalid("since must precede until by at most 24 hours")
	}
	return nil
}

// Validate rules out future evidence, unbounded enumeration and empty ranges.
func (w OccurrenceWindow) Validate() error {
	if w.AsOf.IsZero() || w.Until.After(w.AsOf) {
		return invalid("until cannot be later than the server clock")
	}
	return w.validateBounds()
}

// OccurrenceInput describes a single job in a consistent store snapshot.
// EffectiveAfter excludes instants at or before the current revision took effect.
type OccurrenceInput struct {
	OccurrenceWindow
	ProjectID                  int64
	JobUID, DefinitionEventUID string
	JobName                    string
	Definition                 JobDefinition
	EffectiveAfter             time.Time
	Controls                   PreviewControls
	Runs                       []OccurrenceRun
	IncompleteReasons          []string
}

// OccurrenceRun carries only the identity and timing evidence used to match a run.
type OccurrenceRun struct {
	ProjectID                       int64
	JobUID, DefinitionEventUID, UID string
	OccurrenceKey                   *string
	Status, Trigger, DropReason     string
	StartedAt                       *time.Time
	RecordedAt, UpdatedAt           time.Time
}

// OccurrenceReport describes the evaluated portion of the requested window.
type OccurrenceReport struct {
	OccurrenceWindow
	ProjectID          int64            `json:"project_id"`
	JobUID             string           `json:"job_uid"`
	DefinitionEventUID string           `json:"definition_event_uid"`
	Coverage           string           `json:"coverage" enum:"complete,incomplete,unsupported"`
	Reasons            []string         `json:"reasons"`
	Unmatched          int              `json:"unmatched"`
	Truncated          bool             `json:"truncated"`
	NextSince          *time.Time       `json:"next_since,omitempty"`
	Slots              []OccurrenceSlot `json:"slots"`
}

// OccurrenceSlot separates the state of the evidence from each adapter's verdict.
type OccurrenceSlot struct {
	ScheduledAt time.Time           `json:"scheduled_at"`
	Local       string              `json:"local"`
	Deadline    time.Time           `json:"deadline"`
	State       string              `json:"state" enum:"reported,within_grace,unreported,unknown"`
	Attempts    []OccurrenceAttempt `json:"attempts"`
}

// OccurrenceAttempt is the public projection of an exact match. It never
// includes the occurrence key, free text, or execution details.
type OccurrenceAttempt struct {
	UID               string        `json:"uid"`
	Status            string        `json:"status"`
	Trigger           string        `json:"trigger"`
	TriggerDerived    bool          `json:"trigger_derived"`
	DropReason        string        `json:"drop_reason,omitempty"`
	StartedAt         *time.Time    `json:"started_at,omitempty"`
	StartDelaySeconds *float64      `json:"start_delay_seconds,omitempty"`
	RecordedAt        time.Time     `json:"recorded_at"`
	UpdatedAt         time.Time     `json:"updated_at"`
	Staleness         *RunStaleness `json:"staleness,omitempty"`
}

// CompareOccurrences compares retained observations to scheduled instants.
// No start, receipt time or later success can stand in for an occurrence key.
func CompareOccurrences(in OccurrenceInput) (OccurrenceReport, error) {
	if err := in.Validate(); err != nil {
		return OccurrenceReport{}, err
	}
	out := OccurrenceReport{
		Since: in.Since.UTC(), Until: in.Until.UTC(), AsOf: in.AsOf.UTC(),
		ProjectID: in.ProjectID, JobUID: in.JobUID, DefinitionEventUID: in.DefinitionEventUID,
		Coverage: "complete", Reasons: []string{}, Slots: []OccurrenceSlot{},
	}
	after := out.Since.Add(-time.Nanosecond)
	if !in.EffectiveAfter.IsZero() {
		after = laterOf(after, in.EffectiveAfter.UTC())
	}
	if in.Controls.Passover != nil {
		after = laterOf(after, in.Controls.Passover.UTC())
	}
	preview, err := PreviewControlledJob(in.Definition, nil, in.Controls, after, 1)
	if err != nil || preview.Status != "ready" && preview.Status != "exhausted" {
		out.Coverage = "unsupported"
		reason := preview.Status
		switch {
		case err != nil || in.Controls.PassoverInvalid:
			out.Coverage, reason = "incomplete", "unavailable"
		case reason == "unavailable" && IsRecurringIssueJob(in.Definition):
			reason = "native"
		}
		out.Reasons = []string{reason}
		return out, nil
	}
	for _, reason := range in.IncompleteReasons {
		out.incomplete(reason)
	}
	if in.EffectiveAfter.IsZero() || in.DefinitionEventUID == "" {
		out.incomplete("definition_unknown")
	}
	out.Since = after.Add(time.Nanosecond)
	if !out.Since.Before(out.Until) {
		out.Since = out.Until
		return out, nil
	}

	instants, _, err := walkOccurrences(in.Definition, RecurringProgress{}, after, &out.Until, occurrenceSlotLimit+1, nil)
	if err != nil {
		return OccurrenceReport{}, err
	}
	if len(instants) > occurrenceSlotLimit {
		out.Truncated = true
		out.Until = instants[occurrenceSlotLimit]
		out.NextSince = new(out.Until)
		out.incomplete("slot_limit")
		instants = instants[:occurrenceSlotLimit]
	}
	zone := TriggerLocation(in.Definition.Trigger)
	index := make(map[time.Time]int, len(instants))
	for i, instant := range instants {
		index[instant] = i
		out.Slots = append(out.Slots, OccurrenceSlot{
			ScheduledAt: instant, Local: instant.In(zone).Format(time.RFC3339Nano),
			Deadline: instant.Add(time.Duration(in.Definition.GraceSeconds) * time.Second),
			Attempts: []OccurrenceAttempt{},
		})
	}
	out.matchRuns(in, index)
	for i := range out.Slots {
		out.Slots[i].finalize(out.Coverage, out.AsOf)
	}
	return out, nil
}

func (out *OccurrenceReport) matchRuns(in OccurrenceInput, index map[time.Time]int) {
	for _, r := range in.Runs {
		if r.ProjectID != in.ProjectID || r.JobUID != in.JobUID || r.DefinitionEventUID != "" && r.DefinitionEventUID != in.DefinitionEventUID {
			continue
		}
		trigger, derived := RunTrigger(Summary{Trigger: r.Trigger}, r.OccurrenceKey, r.StartedAt)
		if trigger == "request" {
			continue
		}
		instant, ok := occurrenceInstant(r.OccurrenceKey)
		if ok && (instant.Before(out.Since) || !instant.Before(out.Until)) {
			continue
		}
		i, matched := index[instant]
		// A drop is itself evidence about the keyed slot. It need not have
		// a start, and cannot establish a derived trigger without one.
		if !ok || !matched || r.DefinitionEventUID == "" || trigger == "" && !DropReason(r.DropReason) {
			out.Unmatched++
			out.incomplete("ambiguous")
			continue
		}
		attempt := OccurrenceAttempt{
			UID: r.UID, Status: r.Status, Trigger: trigger, TriggerDerived: derived,
			RecordedAt: r.RecordedAt.UTC(), UpdatedAt: r.UpdatedAt.UTC(),
			Staleness: Staleness(r.Status, r.UpdatedAt.UTC(), in.Definition.TimeoutSeconds, out.AsOf),
		}
		if DropReason(r.DropReason) {
			attempt.DropReason = r.DropReason
		}
		if r.StartedAt != nil {
			attempt.StartedAt = new(r.StartedAt.UTC())
			attempt.StartDelaySeconds = new(r.StartedAt.Sub(instant).Seconds())
		}
		out.Slots[i].Attempts = append(out.Slots[i].Attempts, attempt)
	}
}

func (slot *OccurrenceSlot) finalize(coverage string, asOf time.Time) {
	switch {
	case len(slot.Attempts) > 0:
		slot.State = "reported"
		slices.SortFunc(slot.Attempts, func(a, b OccurrenceAttempt) int { return cmp.Compare(a.UID, b.UID) })
	case coverage != "complete":
		slot.State = "unknown"
	case !asOf.After(slot.Deadline):
		slot.State = "within_grace"
	default:
		slot.State = "unreported"
	}
}

func (out *OccurrenceReport) incomplete(reason string) {
	out.Coverage = "incomplete"
	if !slices.Contains(out.Reasons, reason) {
		out.Reasons = append(out.Reasons, reason)
	}
}

// time.Parse accepts non-RFC3339 spellings and truncates sub-nanosecond
// fractions. Neither should turn an opaque key into an exact match.
func occurrenceInstant(key *string) (time.Time, bool) {
	if key == nil {
		return time.Time{}, false
	}
	parts := stepTimestamp.FindStringSubmatch(*key)
	if parts == nil || len(strings.TrimRight(parts[1], "0")) > 9 {
		return time.Time{}, false
	}
	at, err := time.Parse(time.RFC3339Nano, *key)
	return at.UTC(), err == nil
}
