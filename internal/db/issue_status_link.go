package db

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"strings"
	"time"
)

// ErrIssueStatusLinkRequired identifies mappings reserved for explicit links.
var ErrIssueStatusLinkRequired = fmt.Errorf("%w: Roam block mappings require an explicit link in the destination project", ErrImportValidation)

// Roam mappings confer permission to update a block. Generic imports and
// project moves must never manufacture that permission.
func rejectManualLinkSource(source string) error {
	if strings.HasPrefix(source, "roam-research:") {
		return ErrIssueStatusLinkRequired
	}
	return nil
}

// IssueStatusLinkParams identifies both sides of a manual status link. Unlink
// resolves the external identity from the issue under the project lock.
type IssueStatusLinkParams struct {
	ProjectID, IssueID   int64
	ProjectUID, IssueUID string
	ExternalID, Actor    string
	StaleBefore          time.Time
}

// IssueStatusLinkStore edits existing issue mappings without publishing or importing.
type IssueStatusLinkStore interface {
	LinkIssueStatus(context.Context, IssueStatusLinkParams) (ImportMapping, []Event, error)
	UnlinkIssueStatus(context.Context, IssueStatusLinkParams) (ImportMapping, []Event, error)
}

// LinkIssueStatus attaches an existing block without manufacturing intent.
func (a IssuePublicationSQL) LinkIssueStatus(ctx context.Context, p IssueStatusLinkParams) (ImportMapping, []Event, error) {
	if strings.TrimSpace(p.ExternalID) == "" {
		return ImportMapping{}, nil, fmt.Errorf("%w: block UID is required", ErrImportValidation)
	}
	return a.changeIssueStatusLink(ctx, p, false)
}

// UnlinkIssueStatus discards the mapping and its pending intent together.
func (a IssuePublicationSQL) UnlinkIssueStatus(ctx context.Context, p IssueStatusLinkParams) (ImportMapping, []Event, error) {
	return a.changeIssueStatusLink(ctx, p, true)
}

func (a IssuePublicationSQL) changeIssueStatusLink(ctx context.Context, p IssueStatusLinkParams, unlink bool) (ImportMapping, []Event, error) {
	if strings.TrimSpace(p.Actor) == "" || p.StaleBefore.IsZero() {
		return ImportMapping{}, nil, fmt.Errorf("%w: missing link actor or claim horizon", ErrImportValidation)
	}
	g := IssuePublicationGuard{ProjectID: p.ProjectID, ProjectUID: p.ProjectUID, IssueID: p.IssueID, IssueUID: p.IssueUID}
	var mapping ImportMapping
	var events []Event
	err := a.Transact(ctx, p.ProjectID, func(tx *sql.Tx) error {
		events = nil
		if err := a.RejectSpoke(ctx, tx, p.ProjectID); err != nil {
			return err
		}
		b, err := a.providerBinding(ctx, tx, p.ProjectID, "roam-research")
		if err != nil {
			return err
		}
		if !unlink && !b.Enabled {
			return ErrIssueSyncNotEnabled
		}
		if _, err := a.guardedIssue(ctx, tx, g); err != nil {
			return err
		}
		if err := rejectExternalRoot(ctx, tx, p.IssueID); err != nil {
			return err
		}
		// Only this provider's mapping is a link. Other providers may map the same issue.
		var id sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT MIN(id) FROM import_mappings WHERE project_id=$1 AND issue_id=$2 AND source=$3 AND object_type='issue'`, p.ProjectID, p.IssueID, b.SourceKey).Scan(&id); err != nil {
			return err
		}
		if unlink && !id.Valid {
			return ErrNotFound
		}
		if id.Valid {
			mapping, err = a.MappingByID(ctx, tx, id.Int64)
			if err != nil {
				return err
			}
			if !unlink {
				if mapping.ExternalID != p.ExternalID {
					return fmt.Errorf("%w: issue already links to a different block", ErrImportValidation)
				}
				return nil
			}
		}
		// Admission releases its read transaction before dispatch. Serialize with
		// claim acquisition so a live or retiring write cannot outlast its link.
		result, err := tx.ExecContext(ctx, `UPDATE issue_sync_status SET sync_started_at=NULL
   WHERE binding_id=$1 AND (sync_started_at IS NULL OR (sync_started_at<$2 AND COALESCE(last_attempt_at,'')<$2))`, b.ID, a.Time(p.StaleBefore))
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return ErrIssueSyncAlreadyRunning
		}
		kind := "issue.sync_linked"
		if unlink {
			kind = "issue.sync_unlinked"
			if _, err := tx.ExecContext(ctx, `DELETE FROM import_mappings WHERE id=$1`, mapping.ID); err != nil {
				return err
			}
		} else {
			mapping, err = a.insertIssueStatusLink(ctx, tx, b.SourceKey, p)
			if err != nil {
				return err
			}
		}
		payload, err := json.Marshal(map[string]string{"provider": b.Provider, "source_key": b.SourceKey, "external_id": mapping.ExternalID})
		if err != nil {
			return err
		}
		event, err := a.InsertEvent(ctx, tx, g, kind, p.Actor, string(payload))
		if err != nil {
			return err
		}
		events = []Event{event}
		return nil
	})
	return mapping, events, err
}

func (a IssuePublicationSQL) insertIssueStatusLink(ctx context.Context, tx *sql.Tx, source string, p IssueStatusLinkParams) (ImportMapping, error) {
	// Block UIDs belong to a graph, even when several projects use it.
	var linked bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM import_mappings
 WHERE source=$1 AND external_id=$2 AND object_type='issue')`, source, p.ExternalID).Scan(&linked); err != nil {
		return ImportMapping{}, err
	}
	if linked {
		return ImportMapping{}, fmt.Errorf("%w: block %q in %s already maps to another issue, unlink it in the original project first", ErrImportValidation, p.ExternalID, source)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO import_mappings(source,external_id,object_type,project_id,issue_id)
 VALUES($1,$2,'issue',$3,$4)`, source, p.ExternalID, p.ProjectID, p.IssueID); err != nil {
		return ImportMapping{}, err
	}
	return a.MappingBySource(ctx, tx, p.ProjectID, source, p.ExternalID)
}

// RetireOutboundStatusIntent drops only a superseded local write. An inward
// status change never creates an outbound event or acknowledges a two-way sync.
func (a IssuePublicationSQL) RetireOutboundStatusIntent(ctx context.Context, tx Transaction, issue Issue, status string) error {
	if issue.Status == status {
		return nil
	}
	opposite := "issue.closed"
	if status == "closed" {
		opposite = "issue.reopened"
	}
	mode := `json_extract(b.config_json,'$.status_sync')`
	if a.Postgres {
		mode = `b.config_json::jsonb->>'status_sync'`
	}
	_, err := tx.ExecContext(ctx, `UPDATE import_mappings SET pending_event_uid=NULL
 WHERE issue_id=$1 AND object_type='issue' AND pending_event_uid IS NOT NULL
 AND EXISTS (SELECT 1 FROM events WHERE uid=import_mappings.pending_event_uid AND type=$2)
 AND EXISTS (SELECT 1 FROM issue_sync_bindings b WHERE b.project_id=import_mappings.project_id
 AND b.source_key=import_mappings.source AND `+mode+`='outbound')`, issue.ID, opposite)
	return err
}
