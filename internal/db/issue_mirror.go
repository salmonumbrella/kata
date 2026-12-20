package db

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"slices"

	"go.kenn.io/kata/internal/uid"
)

// IssueMirror is local intent to publish a single imported title. It is never
// exported or replayed, and subsequent edits do not rewrite the queued title.
type IssueMirror struct {
	ProjectID      int64  `json:"project_id"`
	ProjectUID     string `json:"project_uid"`
	IssueID        int64  `json:"issue_id"`
	IssueUID       string `json:"issue_uid"`
	SourceKey      string `json:"source_key"`
	DestinationKey string `json:"destination_key"`
	Title          string `json:"title"`
}

// IssueMirrorStore exposes queued work to the sync runner.
type IssueMirrorStore interface {
	ListIssueMirrors(ctx context.Context, projectID int64, limit int, routes map[string][]string) ([]IssueMirror, error)
	ClearIssueMirror(ctx context.Context, m IssueMirror) error
}

// IssueMirrorMetaPrefix reserves daemon-local work in the installation metadata.
const IssueMirrorMetaPrefix = "issue_publish.mirror.v1:"

// IssueMirrorMetaKey identifies one destination independently of all siblings.
func IssueMirrorMetaKey(projectUID, issueUID, destinationKey string) string {
	return IssueMirrorMetaPrefix + projectUID + ":" + issueUID + ":" + destinationKey
}

// EnqueueIssueMirrors runs only on the create path, in the import transaction.
func EnqueueIssueMirrors(ctx context.Context, tx *sql.Tx, p ImportBatchParams, issue Issue) error {
	if issue.Status != "open" {
		return nil
	}
	for _, dest := range p.MirrorDestinations {
		m := IssueMirror{ProjectID: issue.ProjectID, ProjectUID: issue.ProjectUID, IssueID: issue.ID, IssueUID: issue.UID,
			SourceKey: p.Source, DestinationKey: dest, Title: issue.Title}
		raw, err := json.Marshal(m)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES($1,$2) ON CONFLICT(key) DO NOTHING`,
			IssueMirrorMetaKey(issue.ProjectUID, issue.UID, dest), string(raw))
		if err != nil {
			return fmt.Errorf("queue issue mirror: %w", err)
		}
	}
	return nil
}

// ListIssueMirrors prioritizes recovery of the project's one pending attempt.
// With active routes, only open issues and pending recovery count toward the
// limit. A nil route map lists all retained work for inspection.
func ListIssueMirrors(ctx context.Context, store interface {
	IssuePublicationStore
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, projectID int64, limit int, routes map[string][]string) ([]IssueMirror, error) {
	pending, err := store.PendingIssuePublication(ctx, projectID)
	if err != nil {
		return nil, err
	}
	var first string
	if pending != nil {
		first = pending.MirrorQueueKey
	}
	// The issue ULID starts with 0–7. Bound the scan by the indexed key
	// before shuffling this project's candidates to avoid starving retries.
	rows, err := store.QueryContext(ctx, `SELECT m.value FROM projects p JOIN meta m
		ON m.key >= $1 || p.uid || ':0' AND m.key < $1 || p.uid || ':8'
		LEFT JOIN issues i ON i.project_id=p.id AND i.uid=substr(m.key,length($1)+length(p.uid)+2,$2)
		WHERE p.id=$3 AND ($4 OR m.key=$5 OR (i.status='open' AND i.deleted_at IS NULL))
		ORDER BY (m.key=$5) DESC, random()`, IssueMirrorMetaPrefix, uid.EncodedLen, projectID, routes == nil, first)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var work []IssueMirror
	for len(work) < limit && rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var m IssueMirror
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			return nil, fmt.Errorf("%w: invalid issue mirror", ErrImportValidation)
		}
		if routes != nil && !slices.Contains(routes[m.SourceKey], m.DestinationKey) {
			continue
		}
		work = append(work, m)
	}
	return work, rows.Err()
}

// ClearIssueMirror discards a skipped destination. Successful publications
// remove the same key inside their attachment transaction.
func ClearIssueMirror(ctx context.Context, tx Transaction, m IssueMirror) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key=$1`, IssueMirrorMetaKey(m.ProjectUID, m.IssueUID, m.DestinationKey))
	return err
}

// PurgeIssueMirrors deletes every queued title for an issue, or the entire
// project when issueUID is empty. Call in the permanent deletion transaction.
func PurgeIssueMirrors(ctx context.Context, tx Transaction, projectUID, issueUID string) error {
	prefix := IssueMirrorMetaPrefix + projectUID + ":"
	if issueUID != "" {
		prefix = IssueMirrorMetaKey(projectUID, issueUID, "")
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE substr(key,1,length($1))=$1`, prefix)
	return err
}
