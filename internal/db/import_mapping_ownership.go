package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// ValidateSyncMappingWrite protects status links and content ownership during
// ordinary mapping upserts. Both stores call it within their write transaction.
func ValidateSyncMappingWrite(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, p ImportMappingParams) error {
	if p.ObjectType != "issue" {
		return nil
	}
	var linkedIssue sql.NullInt64
	err := q.QueryRowContext(ctx, `SELECT issue_id FROM import_mappings
 WHERE project_id=$1 AND source=$2 AND external_id=$3 AND object_type='issue' AND status_only=TRUE`, p.ProjectID, p.Source, p.ExternalID).Scan(&linkedIssue)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil {
		if !linkedIssue.Valid || p.IssueID == nil || *p.IssueID != linkedIssue.Int64 || p.CommentID != nil || p.LinkID != nil || p.Label != nil {
			return fmt.Errorf("%w: status link cannot be retargeted by an import mapping", ErrImportValidation)
		}
		return nil
	}
	var bound int
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM issue_sync_bindings WHERE project_id=$1 AND source_key=$2`, p.ProjectID, p.Source).Scan(&bound); err != nil {
		return err
	}
	if bound == 0 {
		return nil
	}
	if p.IssueID == nil {
		return fmt.Errorf("%w: sync mapping requires an issue", ErrImportValidation)
	}
	var valid int
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM issues WHERE id=$1 AND project_id=$2`, *p.IssueID, p.ProjectID).Scan(&valid); err != nil {
		return err
	}
	if valid == 0 {
		return fmt.Errorf("%w: sync mapping issue belongs to another project", ErrImportValidation)
	}
	var conflicts int
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM import_mappings m
 WHERE m.project_id=$1 AND m.issue_id=$2 AND m.object_type='issue'
 AND NOT (m.source=$3 AND m.external_id=$4)
 AND (m.source=$3 OR (m.status_only=FALSE AND EXISTS
   (SELECT 1 FROM issue_sync_bindings b WHERE b.project_id=m.project_id AND b.source_key=m.source)))`, p.ProjectID, *p.IssueID, p.Source, p.ExternalID).Scan(&conflicts); err != nil {
		return err
	}
	if conflicts != 0 {
		return fmt.Errorf("%w: issue already has a sync mapping or content owner", ErrImportValidation)
	}
	return nil
}

// ImportLinkTouchesStatusOnly checks both endpoints against this source's
// links, including targets omitted from the current import batch.
func ImportLinkTouchesStatusOnly(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, projectID int64, source string, fromID, toID int64) (bool, error) {
	var count int
	err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM import_mappings
 WHERE project_id=$1 AND source=$2 AND object_type='issue' AND status_only=TRUE
 AND issue_id IN ($3,$4)`, projectID, source, fromID, toID).Scan(&count)
	return count != 0, err
}
