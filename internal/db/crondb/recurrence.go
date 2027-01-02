package crondb

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"sort"
	"strings"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/metadata"
	"go.kenn.io/kata/internal/recurrence"
)

// ValidateRecurrenceCore validates a rule, start date, and timezone together
// and returns the first occurrence used to initialize the recurrence cursor.
func ValidateRecurrenceCore(rule, dtstart, timezone string) (*string, error) {
	first, err := recurrence.Next(rule, dtstart, timezone)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", db.ErrInvalidRecurrence, err)
	}
	return first, nil
}

// RecomputeRecurrenceCursor validates a changed schedule and aligns the last
// issue's key with it in the same transaction. Closing that issue walks from
// its own key, independently of the saved cursor.
func RecomputeRecurrenceCursor(ctx context.Context, tx *sql.Tx, current db.Recurrence, rule, dtstart, timezone string) (*string, error) {
	first, err := ValidateRecurrenceCore(rule, dtstart, timezone)
	if err != nil {
		return nil, err
	}
	if first == nil {
		return nil, fmt.Errorf("%w: recurrence has no first occurrence", db.ErrInvalidRecurrence)
	}
	if current.LastMaterializedUID == nil {
		return first, nil
	}

	// Older releases could leave last_materialized_uid pointing to an earlier issue.
	var key, latest, raw string
	if err := tx.QueryRowContext(ctx, `SELECT occurrence_key,
		(SELECT MAX(occurrence_key) FROM issues WHERE recurrence_id = i.recurrence_id), metadata
		FROM issues i WHERE uid = $1 AND recurrence_id = $2`,
		*current.LastMaterializedUID, current.ID,
	).Scan(&key, &latest, &raw); err != nil {
		return nil, fmt.Errorf("load last materialized recurrence issue: %w", err)
	}
	if shouldMoveOccurrence(key, latest, *first, raw, timezone) {
		if _, err := tx.ExecContext(ctx, `UPDATE issues SET occurrence_key = $1 WHERE uid = $2 AND recurrence_id = $3`,
			*first, *current.LastMaterializedUID, current.ID); err != nil {
			return nil, fmt.Errorf("move recurrence occurrence: %w", err)
		}
		key = *first
	}
	next, err := recurrence.Walk(rule, dtstart, timezone, key)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", db.ErrInvalidRecurrence, err)
	}
	return next, nil
}

func shouldMoveOccurrence(key, latest, first, raw, timezone string) bool {
	if key != latest || first <= key {
		return false
	}
	day, present, err := metadata.ScheduledOnCalendarDate(raw, timezone, timezone)
	return err == nil && present && day == first
}

// ValidateRecurrenceTemplate enforces the invariants required when a template
// is materialized into an issue.
func ValidateRecurrenceTemplate(title string, metadata jsontext.Value) error {
	if strings.TrimSpace(title) == "" {
		return fmt.Errorf("%w: template_title must be non-empty", db.ErrInvalidRecurrence)
	}
	_, err := validatedRecurrenceTemplateMetadata(metadata)
	return err
}

// ValidateRecurrenceTemplatePatch permits legacy work values only when the
// patch leaves the saved metadata untouched.
func ValidateRecurrenceTemplatePatch(title string, saved jsontext.Value, supplied *jsontext.Value) error {
	if supplied != nil {
		return ValidateRecurrenceTemplate(title, *supplied)
	}
	if strings.TrimSpace(title) == "" {
		return fmt.Errorf("%w: template_title must be non-empty", db.ErrInvalidRecurrence)
	}
	object, err := decodeRecurrenceTemplateMetadata(saved)
	if err != nil {
		return err
	}
	return validateRecurrenceTemplateMetadataObject(object, retainedMetadata)
}

// ComposeRecurrenceIssueMetadata stamps the occurrence's civil date and
// authoritative IANA timezone before validating the resulting issue metadata.
// The order preserves compatibility with templates written by older versions:
// obsolete values in these two generated fields cannot block materialization.
func ComposeRecurrenceIssueMetadata(
	templateMetadata jsontext.Value,
	occurrenceKey string,
	timezone string,
) (jsontext.Value, error) {
	return composeRecurrenceIssueMetadata(templateMetadata, occurrenceKey, timezone, true)
}

// ComposeExistingRecurrenceIssueMetadata updates recurrence fields on an
// existing issue while preserving its native recurring delivery metadata.
func ComposeExistingRecurrenceIssueMetadata(
	issueMetadata jsontext.Value,
	occurrenceKey string,
	timezone string,
) (jsontext.Value, error) {
	return composeRecurrenceIssueMetadata(issueMetadata, occurrenceKey, timezone, false)
}

func composeRecurrenceIssueMetadata(
	metadataValue jsontext.Value,
	occurrenceKey string,
	timezone string,
	template bool,
) (jsontext.Value, error) {
	object, err := decodeRecurrenceTemplateMetadata(metadataValue)
	if err != nil {
		return nil, err
	}
	scheduledOn, err := json.Marshal(occurrenceKey)
	if err != nil {
		return nil, fmt.Errorf("marshal recurrence scheduled_on: %w", err)
	}
	timezoneValue, err := json.Marshal(timezone)
	if err != nil {
		return nil, fmt.Errorf("marshal recurrence timezone: %w", err)
	}
	object["scheduled_on"] = scheduledOn
	object["timezone"] = timezoneValue
	if template {
		err = validateRecurrenceTemplateMetadataObject(object, inheritedTemplate)
	} else {
		err = validateRecurrenceIssueMetadataObject(object, retainedMetadata)
	}
	if err != nil {
		return nil, err
	}
	value, err := json.Marshal(object)
	if err != nil {
		return nil, fmt.Errorf("marshal recurrence issue metadata: %w", err)
	}
	return value, nil
}

func validatedRecurrenceTemplateMetadata(value jsontext.Value) (map[string]jsontext.Value, error) {
	object, err := decodeRecurrenceTemplateMetadata(value)
	if err != nil {
		return nil, err
	}
	if err := validateRecurrenceTemplateMetadataObject(object, suppliedTemplate); err != nil {
		return nil, err
	}
	return object, nil
}

func decodeRecurrenceTemplateMetadata(value jsontext.Value) (map[string]jsontext.Value, error) {
	if len(value) == 0 {
		return map[string]jsontext.Value{}, nil
	}
	var object map[string]jsontext.Value
	if err := json.Unmarshal(value, &object); err != nil {
		return nil, fmt.Errorf("%w: template_metadata must be a JSON object: %v", db.ErrInvalidRecurrence, err)
	}
	if object == nil {
		return nil, fmt.Errorf("%w: template_metadata must be a JSON object, got null", db.ErrInvalidRecurrence)
	}
	return object, nil
}

type recurrenceMetadataSource int

const (
	suppliedTemplate recurrenceMetadataSource = iota
	inheritedTemplate
	retainedMetadata
)

func validateRecurrenceTemplateMetadataObject(object map[string]jsontext.Value, source recurrenceMetadataSource) error {
	keys := make([]string, 0, len(object))
	for key := range object {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if db.RecurringMetadataKey(key) {
			return fmt.Errorf("%w: template_metadata %q is system delivery state", db.ErrInvalidRecurrence, key)
		}
	}
	return validateRecurrenceIssueMetadataObject(object, source)
}

func validateRecurrenceIssueMetadataObject(object map[string]jsontext.Value, source recurrenceMetadataSource) error {
	keys := make([]string, 0, len(object))
	for key := range object {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if db.RecurringMetadataKey(key) {
			continue
		}
		if _, reserved := metadata.IssueRegistry[key]; !reserved {
			continue
		}
		// Preserve legacy values on existing issues; omit them from new occurrences.
		work := key == "work.attention" || key == "work.pr_state"
		if work && source == retainedMetadata {
			continue
		}
		if err := metadata.ValidateCreateValue(metadata.IssueRegistry, key, object[key]); err != nil {
			if work && source == inheritedTemplate {
				delete(object, key)
				continue
			}
			return fmt.Errorf("%w: template_metadata %q: %v", db.ErrInvalidRecurrence, key, err)
		}
	}
	return nil
}

// NormalizeRecurrenceLabels validates, normalizes, sorts, and de-duplicates
// recurrence template labels using the issue-label alphabet.
func NormalizeRecurrenceLabels(labels []string) ([]string, error) {
	seen := make(map[string]struct{}, len(labels))
	normalized := make([]string, 0, len(labels))
	for _, raw := range labels {
		label := strings.TrimSpace(strings.ToLower(raw))
		if len(label) == 0 || len(label) > 64 {
			return nil, fmt.Errorf("%w: label %q must be 1-64 characters", db.ErrLabelInvalid, label)
		}
		for _, char := range label {
			if char >= 'a' && char <= 'z' || char >= '0' && char <= '9' || strings.ContainsRune("._:-", char) {
				continue
			}
			return nil, fmt.Errorf("%w: label %q contains invalid characters", db.ErrLabelInvalid, label)
		}
		if _, exists := seen[label]; exists {
			continue
		}
		seen[label] = struct{}{}
		normalized = append(normalized, label)
	}
	sort.Strings(normalized)
	return normalized, nil
}

// RecurrenceSchedulePayload returns the issue change for replicas that don't run the recurrence.
func RecurrenceSchedulePayload(before, after jsontext.Value, revision int64, updatedAt string) ([]byte, error) {
	diff, err := metadata.Diff(before, after)
	if err != nil || len(diff) == 0 {
		return nil, err
	}
	return db.MarshalIssueMetadataUpdatePayload(diff, revision, updatedAt)
}
