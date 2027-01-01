package db

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"errors"
	"fmt"

	"go.kenn.io/kata/internal/metadata"
)

// ChecklistSkipEventFeature identifies paired checklist completion and applicability.
const ChecklistSkipEventFeature = "checklist_skip_v1"

// A full issue document can replace an existing checklist by omission.
func checklistEventValues(kind string, payload jsontext.Value) (from, to jsontext.Value, writes bool) {
	switch kind {
	case "issue.created", "issue.snapshot", RepeatedImportEventType, "projection.issue":
		doc := PayloadMap(payload)
		return nil, PayloadMap(doc["metadata"])["checklist"], true
	case "issue.moved":
		snapshot := PayloadMap(payload)["snapshot"]
		if len(snapshot) == 0 {
			return nil, nil, false
		}
		return checklistEventValues("issue.snapshot", snapshot)
	case "issue.metadata_updated":
		diff := PayloadMap(PayloadMap(payload)["diff"])
		raw, ok := diff["checklist"]
		if !ok {
			return nil, nil, false
		}
		change := PayloadMap(raw)
		return change["from"], change["to"], true
	default:
		return nil, nil, false
	}
}

func payloadChecklistSkipFeature(kind, payload string) string {
	from, to, _ := checklistEventValues(kind, jsontext.Value(payload))
	if metadata.ChecklistHasSkip(from) || metadata.ChecklistHasSkip(to) {
		return ChecklistSkipEventFeature
	}
	return ""
}

func validatedChecklistSkip(raw jsontext.Value) (bool, error) {
	supplied, active := metadata.ChecklistSkipState(raw)
	if supplied {
		if err := metadata.Validate(metadata.IssueRegistry, "checklist", raw); err != nil {
			return false, err
		}
	}
	return active, nil
}

// CheckMoveChecklist reports whether a move emits a federation snapshot.
// Validate its metadata before either preview or mutation, while the source
// issue and its binding still belong to the same transaction.
func CheckMoveChecklist(ctx context.Context, tx *sql.Tx, in MoveIssueProjectIn) (bool, error) {
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT i.metadata FROM issues i
 JOIN federation_bindings b ON b.project_id=i.project_id
 WHERE i.id=$1 AND i.project_id=$2`, in.IssueID, in.FromProjectID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if _, err := validatedChecklistSkip(PayloadMap(jsontext.Value(raw))["checklist"]); err != nil {
		return false, fmt.Errorf("repair the checklist before moving this issue: %w", err)
	}
	return true, nil
}

// AdoptionChecklistFeature checks the issue documents copied by adoption.
// Keep the scan out of routine project polling and ordinary ingest.
func AdoptionChecklistFeature(ctx context.Context, tx *sql.Tx, projectID int64) (string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT uid, metadata FROM issues WHERE project_id=$1`, projectID)
	if err != nil {
		return "", err
	}
	defer func() { _ = rows.Close() }()
	var feature string
	for rows.Next() {
		var issueUID, raw string
		if err := rows.Scan(&issueUID, &raw); err != nil {
			return "", err
		}
		active, err := validatedChecklistSkip(PayloadMap(jsontext.Value(raw))["checklist"])
		if err != nil {
			return "", fmt.Errorf("%w: adoption issue %s checklist: %v", ErrFederationIngestValidation, issueUID, err)
		}
		if active {
			// Every snapshot must pass fresh-write validation, even after a skip.
			feature = ChecklistSkipEventFeature
		}
	}
	return feature, rows.Err()
}

// CheckFreshChecklistWrite runs after authorization and duplicate recognition.
// A legacy replacement can omit the skip field from both sides of its diff.
func CheckFreshChecklistWrite(ctx context.Context, tx *sql.Tx, supported string, event RemoteEvent) error {
	from, to, writes := checklistEventValues(event.Type, event.Payload)
	if !writes {
		return nil
	}
	hasSkip, validationErr := validatedChecklistSkip(to)
	if validationErr != nil {
		return fmt.Errorf("%w: event %s checklist: %v", ErrFederationIngestValidation, event.EventUID, validationErr)
	}
	missing := RequireEventFeatures(supported, ChecklistSkipEventFeature)
	if missing == nil {
		return nil
	}
	if hasSkip || metadata.ChecklistHasSkip(from) {
		return missing
	}
	if event.IssueUID == nil {
		return nil
	}
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT metadata FROM issues WHERE uid=$1`, *event.IssueUID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if metadata.ChecklistHasSkip(PayloadMap(jsontext.Value(raw))["checklist"]) {
		return missing
	}
	return nil
}
