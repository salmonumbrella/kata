package crondb

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/metadata"
	"go.kenn.io/kata/internal/recurrence"
)

var syncTitlePrefix = regexp.MustCompile(`^\[([A-Za-z]+)(?: (?:#[0-9]+|[^\]\n]+-[0-9]+|[0-9a-fA-F]{8}))?\] `)

var syncApps = []string{"github", "gitlab", "linear", "plane", "notion", "todoist", "ticktick", "twenty"}

// WithoutSyncText removes only presentation copied from the issue into the repeat.
// Imports can update title and body independently, so find the last write of each.
// Joining a hub replaces those writes with snapshots that name no source.
func WithoutSyncText(ctx context.Context, tx *sql.Tx, issueID int64, template db.RecurrenceTemplate) (db.RecurrenceTemplate, error) {
	var source string
	var snapshot sql.Null[db.SourceSnapshot]
	var tickTickLabel bool // Only labels the sync added have a mapping.
	err := tx.QueryRowContext(ctx, `SELECT source, source_snapshot,
		EXISTS (SELECT 1 FROM import_mappings WHERE issue_id = $1 AND object_type = 'label' AND label = 'ticktick')
		FROM import_mappings WHERE issue_id = $1 AND object_type = 'issue'`, issueID).Scan(&source, &snapshot, &tickTickLabel)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return template, err
	}
	app, _, _ := strings.Cut(source, ":")
	if !slices.Contains(syncApps, app) { // No mapping leaves app empty.
		return template, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT type, payload FROM events
		WHERE issue_id = $1 AND type IN ('issue.created', 'issue.updated', 'issue.snapshot')
		ORDER BY id DESC`, issueID)
	if err != nil {
		return template, err
	}
	defer func() { _ = rows.Close() }()
	var haveTitle, haveBody bool
	for (!haveTitle || !haveBody) && rows.Next() {
		var kind string
		var payload []byte
		if err := rows.Scan(&kind, &payload); err != nil {
			return template, err
		}
		var event struct {
			Source string  `json:"source"`
			Title  *string `json:"title"`
			Body   *string `json:"body"`
		}
		if err := json.Unmarshal(payload, &event); err != nil {
			return template, err
		}
		if kind != "issue.snapshot" && !strings.HasPrefix(event.Source, app+":") {
			continue
		}
		if !haveTitle && event.Title != nil {
			haveTitle = true
			if app != "ticktick" || !tickTickLabel {
				template.Title = removeImportPrefix(template.Title, *event.Title, app, snapshot.V)
			}
		}
		if !haveBody && event.Body != nil {
			haveBody = true
			template.Body = removeImportLine(template.Body, *event.Body, app)
		}
	}
	return template, rows.Err()
}

func removeImportPrefix(title, recorded, app string, snapshot db.SourceSnapshot) string {
	// A Kata edit that matches the source records no event, so prefer the saved pair.
	if snapshot.ImportedTitle != nil {
		recorded = *snapshot.ImportedTitle
	}
	if snapshot.Title != nil && strings.TrimSpace(*snapshot.Title) == strings.TrimSpace(recorded) {
		return title
	}
	match := syncTitlePrefix.FindStringSubmatch(recorded)
	if match == nil || !strings.EqualFold(match[1], app) {
		return title
	}
	if plain := strings.TrimPrefix(title, match[0]); strings.TrimSpace(plain) != "" {
		return plain
	}
	return title
}

func removeImportLine(body, recorded, app string) string {
	const marker = "\n---\nImported from "
	recorded = strings.ReplaceAll(recorded, "\r\n", "\n")
	i := strings.LastIndex(recorded, marker)
	if i < 0 {
		return body
	}
	name, link, ok := strings.Cut(recorded[i+len(marker):], ": ")
	if !ok || !strings.EqualFold(name, app) {
		return body
	}
	link, _, _ = strings.Cut(link, "\n") // A snapshot may hold text typed below.
	footer := "---\nImported from " + name + ": " + link
	plain := strings.ReplaceAll(body, "\r\n", "\n")
	start := strings.LastIndex("\n"+plain+"\n", "\n"+footer+"\n")
	if start < 0 {
		return body
	}
	before := strings.TrimRight(plain[:start], "\n")
	after := plain[start+len(footer):]
	if before == "" {
		return strings.TrimPrefix(after, "\n")
	}
	return before + after
}

// ValidateRecurrenceCore validates a rule, start date, and timezone together
// and returns the first occurrence used to initialize the recurrence cursor.
func ValidateRecurrenceCore(rule, dtstart, timezone string) (*string, error) {
	first, err := recurrence.Next(rule, dtstart, timezone)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", db.ErrInvalidRecurrence, err)
	}
	return first, nil
}

// RecomputeRecurrenceCursor returns the next occurrence for an effective
// schedule. Existing recurrences advance from their last materialized issue;
// recurrences without one start at the schedule's first occurrence.
func RecomputeRecurrenceCursor(rule, dtstart, timezone string, lastOccurrenceKey *string) (*string, error) {
	if lastOccurrenceKey == nil {
		return ValidateRecurrenceCore(rule, dtstart, timezone)
	}
	next, err := recurrence.Walk(rule, dtstart, timezone, *lastOccurrenceKey)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", db.ErrInvalidRecurrence, err)
	}
	return next, nil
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
