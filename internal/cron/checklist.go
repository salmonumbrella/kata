package cron

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
)

// APIVersionRecurringChecklist is the first daemon API that preserves
// checklist templates on native recurring jobs.
const APIVersionRecurringChecklist = "0.161.0"

// RecurringChecklistFeature identifies the portable checklist format.
const RecurringChecklistFeature = "cron_recurring_checklist_v1"

// HasChecklist reports whether the definition carries a checklist template.
func (j JobDefinition) HasChecklist() bool {
	return j.Issue != nil && j.Issue.Checklist != nil
}

// UnmarshalJSON distinguishes omission from null and empty arrays before an
// optional slice can lose that distinction during a round trip.
func (p *IssuePolicy) UnmarshalJSON(input []byte) error {
	type wirePolicy IssuePolicy
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(input, &fields); err != nil {
		return err
	}
	if raw, ok := fields["checklist"]; ok {
		if raw.Kind() != '[' {
			return invalid("checklist must be a nonempty array of strings")
		}
		var items []jsontext.Value
		if err := json.Unmarshal(raw, &items); err != nil {
			return err
		}
		if len(items) == 0 {
			return invalid("checklist must contain at least one step")
		}
		for _, item := range items {
			if item.Kind() != '"' {
				return invalid("checklist steps must be strings")
			}
		}
	}
	var value wirePolicy
	if err := json.Unmarshal(input, &value, json.RejectUnknownMembers(true)); err != nil {
		return err
	}
	*p = IssuePolicy(value)
	return nil
}
