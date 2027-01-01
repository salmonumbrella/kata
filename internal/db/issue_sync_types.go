package db

import (
	"context"
	"encoding/json/jsontext"
	"fmt"
	"time"
)

// PurgeSyncSources names enabled syncs before the purge deletes their mappings.
func PurgeSyncSources(ctx context.Context, tx Transaction, issueID int64) (string, error) {
	var sources string
	err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(string_agg(provider || ' (' || display_name || ')', ', ' ORDER BY provider), '')
		FROM (
			SELECT DISTINCT b.provider, b.display_name
			FROM import_mappings m
			JOIN issue_sync_bindings b ON b.project_id = m.project_id AND b.source_key = m.source
			WHERE m.issue_id = $1 AND m.object_type = 'issue' AND b.enabled = 1
		) AS sources`, issueID).Scan(&sources)
	if err != nil {
		return "", fmt.Errorf("read purge sync sources: %w", err)
	}
	return sources, nil
}

// IssueSyncBinding mirrors issue_sync_bindings, the durable association
// between one kata project and one external issue provider source.
type IssueSyncBinding struct {
	ID              int64
	ProjectID       int64
	Provider        string
	SourceKey       string
	RemoteID        string
	DisplayName     string
	Config          jsontext.Value
	Enabled         bool
	IntervalSeconds int
	LastCursorAt    *time.Time
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// IssueSyncStatus records runner state and the latest observed sync outcome
// for one binding.
type IssueSyncStatus struct {
	BindingID     int64
	ProjectID     int64
	SyncStartedAt *time.Time
	LastAttemptAt *time.Time
	LastSuccessAt *time.Time
	LastErrorAt   *time.Time
	LastError     string
	LastCreated   int
	LastUpdated   int
	LastUnchanged int
	LastComments  int
}

// IssueSyncBindingPrecondition fences enable validation against a binding snapshot.
// ID zero expects absence; otherwise config and interval must match exactly.
type IssueSyncBindingPrecondition struct {
	ID              int64
	Config          jsontext.Value
	IntervalSeconds int
}

// UpsertIssueSyncBindingParams creates or re-enables the binding for a
// project. SourceKey is caller-derived, normally "<provider>:<remote_id>".
type UpsertIssueSyncBindingParams struct {
	ExpectedBinding *IssueSyncBindingPrecondition
	ProjectID       int64
	Provider        string
	SourceKey       string
	RemoteID        string
	DisplayName     string
	Config          jsontext.Value
	IntervalSeconds int
}

// IssueSyncSuccessParams records a completed sync and advances the import
// cursor to CursorAt.
type IssueSyncSuccessParams struct {
	// StatusError retains a blocked status warning while content advances.
	// An empty value records complete success and clears the previous warning.
	StatusError string
	// RetainClaim is used only when an admitted provider write may still finish.
	RetainClaim      bool
	BindingUpdatedAt *time.Time
	BindingID        int64
	StartedAt        time.Time
	At               time.Time
	CursorAt         time.Time
	LastCreated      int
	LastUpdated      int
	LastUnchanged    int
	LastComments     int
}

// IssueSyncErrorParams records a failed sync attempt without advancing the
// import cursor.
type IssueSyncErrorParams struct {
	RetainClaim bool
	BindingID   int64
	StartedAt   time.Time
	At          time.Time
	Error       string
}

// IssueSyncBindingUpdateParams refreshes mutable provider-owned display/config
// fields while preserving the source key and stable remote id.
type IssueSyncBindingUpdateParams struct {
	// ReplaceProviderCheckpoint permits a claimed worker to stage its provider checkpoint.
	ReplaceProviderCheckpoint bool
	// StartedAt fences runner-owned updates to an active claim when set.
	StartedAt        *time.Time
	BindingUpdatedAt *time.Time
	BindingID        int64
	DisplayName      string
	Config           jsontext.Value
}
