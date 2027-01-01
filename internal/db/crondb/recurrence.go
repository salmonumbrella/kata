package crondb

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/metadata"
	"go.kenn.io/kata/internal/recurrence"
)

type syncText struct {
	prefix, footer *regexp.Regexp
}

func syncPatterns(name, number string) syncText {
	return syncText{
		prefix: regexp.MustCompile(`^\[` + name + number + `\] `),
		footer: regexp.MustCompile(`(?m)^---\r?\nImported from ` + name + `: https?://[^[:space:]]+\r?$`),
	}
}

var recurrenceSyncText = map[string]syncText{
	"github":   syncPatterns("GitHub", ` #[0-9]+`),
	"gitlab":   syncPatterns("GitLab", ` #[0-9]+`),
	"linear":   syncPatterns("Linear", ` [A-Za-z0-9_-]+-[0-9]+`),
	"plane":    syncPatterns("Plane", ` .+?-[0-9]+`),
	"notion":   syncPatterns("Notion", ""),
	"todoist":  syncPatterns("Todoist", ""),
	"ticktick": syncPatterns("TickTick", ""),
	"twenty":   syncPatterns("Twenty", ` [0-9a-f]{8}`),
}

// WithoutSyncText removes only presentation copied from the issue into the repeat.
func WithoutSyncText(ctx context.Context, tx *sql.Tx, issueID int64, template db.RecurrenceTemplate) (db.RecurrenceTemplate, error) {
	rows, err := tx.QueryContext(ctx, `SELECT m.source, m.source_snapshot, i.title, i.body,
		(SELECT payload FROM events WHERE issue_id = $1 AND type = $2 ORDER BY id DESC LIMIT 1)
		FROM import_mappings m JOIN issues i ON i.id = m.issue_id
		WHERE m.issue_id = $1 AND m.object_type = 'issue'`, issueID, db.IssuePublishedEventType)
	if err != nil {
		return template, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var source, title, body string
		var snapshot *db.SourceSnapshot
		var published *string
		if err := rows.Scan(&source, &snapshot, &title, &body, &published); err != nil {
			return template, err
		}
		provider, _, _ := strings.Cut(source, ":")
		p, ok := recurrenceSyncText[provider]
		if !ok {
			continue
		}
		if snapshot == nil {
			snapshot = &db.SourceSnapshot{}
		}
		prefix, footer := p.prefix.FindString(title), p.lastFooter(body)
		if published != nil {
			if snapshot.ImportedTitle == nil {
				continue
			}
			var event struct {
				URL string `json:"url"`
			}
			if err := json.Unmarshal([]byte(*published), &event); err != nil {
				return template, err
			}
			if !strings.HasPrefix(*snapshot.ImportedTitle, prefix) {
				prefix = ""
			}
			if !strings.HasSuffix(strings.TrimSuffix(footer, "\r"), ": "+event.URL) {
				footer = ""
			}
		}
		original := p.originalText(provider, snapshot)
		if original.Title == "" || !strings.HasPrefix(template.Title, original.Title) {
			if plain := strings.TrimPrefix(template.Title, prefix); strings.TrimSpace(plain) != "" {
				template.Title = plain
			}
		}
		template.Body = withoutFooter(template.Body, footer, original.Body)
	}
	return template, rows.Err()
}

// GitHub and TickTick snapshot the rendered body, including older GitHub
// snapshots without ImportedTitle. TickTick also snapshots the rendered title.
func (p syncText) originalText(provider string, snapshot *db.SourceSnapshot) db.RecurrenceTemplate {
	var original db.RecurrenceTemplate
	if snapshot.Title != nil && provider != "ticktick" {
		original.Title = *snapshot.Title
	}
	if snapshot.Body != nil {
		original.Body = *snapshot.Body
		if provider == "github" || provider == "ticktick" {
			original.Body = strings.TrimSuffix(original.Body, p.lastFooter(original.Body))
		}
	}
	return original
}

func (p syncText) lastFooter(body string) string {
	matches := p.footer.FindAllString(body, -1)
	if len(matches) == 0 {
		return ""
	}
	return matches[len(matches)-1]
}

func withoutFooter(body, footer, original string) string {
	if footer == "" || strings.Contains("\n"+original+"\n", "\n"+footer+"\n") {
		return body
	}
	start := strings.LastIndex("\n"+body+"\n", "\n"+footer+"\n")
	if start < 0 {
		return body
	}
	before := strings.TrimRight(body[:start], "\r\n")
	after := body[start+len(footer):]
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
