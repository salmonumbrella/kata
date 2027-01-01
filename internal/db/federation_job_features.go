package db

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"
)

// JobDefinitionEvent derives membership from the declared event registry.
func JobDefinitionEvent(kind string) bool {
	return IsCronDefinitionEvent(kind) && strings.HasPrefix(kind, "cron.job.")
}

// Classify presence independently of authoring validation. A malformed
// checklist must still be withheld from a reader that cannot represent it.
func payloadHasRecurringChecklist(kind, payload string) (bool, error) {
	if !JobDefinitionEvent(kind) || payload == "" {
		return false, nil
	}
	var envelope struct {
		Definition jsontext.Value `json:"definition"`
	}
	if err := json.Unmarshal([]byte(payload), &envelope); err != nil {
		return false, fmt.Errorf("%w: invalid job event payload: %v", ErrFederationIngestValidation, err)
	}
	return definitionHasRecurringChecklist(envelope.Definition)
}

func definitionHasRecurringChecklist(raw jsontext.Value) (bool, error) {
	if len(raw) == 0 {
		return false, nil
	}
	var definition struct {
		Issue *struct {
			Checklist jsontext.Value `json:"checklist"`
		} `json:"issue"`
	}
	if err := json.Unmarshal(raw, &definition); err != nil {
		return false, fmt.Errorf("%w: invalid job definition: %v", ErrFederationIngestValidation, err)
	}
	return definition.Issue != nil && len(definition.Issue.Checklist) != 0, nil
}

// Include disabled jobs and tombstones. Escaped member names must reach
// the same JSON classifier as literal names on both storage backends.
func projectRecurringChecklistRequired(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, projectUID string) (bool, error) {
	const query = `SELECT j.definition_json FROM cron_jobs j JOIN projects p ON p.id=j.project_id WHERE p.uid=$1 AND (j.definition_json LIKE '%"checklist"%' OR j.definition_json LIKE '%\u%' ESCAPE '!')`
	rows, err := q.QueryContext(ctx, query, projectUID)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return false, err
		}
		required, err := definitionHasRecurringChecklist(jsontext.Value(raw))
		if err != nil {
			return false, err
		}
		if required {
			return true, nil
		}
	}
	return false, rows.Err()
}

// projectRetainedRecurringChecklist checks history only at destructive adoption.
func projectRetainedRecurringChecklist(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, projectUID string) (bool, error) {
	const query = `SELECT e.type,e.payload FROM events e JOIN projects p ON p.id=e.project_id WHERE p.uid=$1 AND e.type LIKE 'cron.job.%' AND (e.payload LIKE '%"checklist"%' OR e.payload LIKE '%\u%' ESCAPE '!')`
	rows, err := q.QueryContext(ctx, query, projectUID)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var kind, payload string
		if err := rows.Scan(&kind, &payload); err != nil {
			return false, err
		}
		required, err := payloadHasRecurringChecklist(kind, payload)
		if err != nil || required {
			return required, err
		}
	}
	return false, rows.Err()
}
