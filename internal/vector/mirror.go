package vector

import (
	"context"
	"fmt"
	"slices"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/embedding"
	"go.kenn.io/kit/search/sqlquery"
)

const mirrorPageSize = 500

// RefreshMirror synchronizes issue_mirror with the canonical store: it
// upserts new/edited issues (rendering the embed recipe) and removes rows —
// plus their vectors in every generation — for issues that left the feed
// (soft-deleted, purged, or their project deleted). Dropping soft-deleted
// issues is a privacy contract: mirror content is sent to the embedding
// endpoint, and deleting an issue must stop that outbound flow. A restore
// puts the issue back in the feed, re-mirroring and re-embedding it. It
// returns the number of rows written or removed. A nil allowed callback permits
// every project.
func (ix *Index) RefreshMirror(ctx context.Context, store db.Storage, allowed func(context.Context, string) (bool, error)) (int, error) {
	if ix.pg != nil {
		return ix.pg.refreshMirror(ctx, store, allowed)
	}
	known, err := loadMirrorKeys(ctx, ix.db, `SELECT issue_uid, content_revision, project_uid FROM issue_mirror`)
	if err != nil {
		return 0, fmt.Errorf("vector: scan mirror keys: %w", err)
	}
	changed, stale, err := syncMirror(ctx, store.ListIssueContentRevisions, issueMirrorKey, known, allowed, func(page []db.IssueContentRevision) (int, error) {
		issues, err := loadMirrorIssues(ctx, store, page)
		if err != nil {
			return 0, err
		}
		changed := 0
		for _, issue := range issues {
			res, err := ix.db.ExecContext(ctx, `
			INSERT INTO issue_mirror (issue_uid, project_uid, content, content_revision)
			VALUES (?, ?, ?, ?)
			ON CONFLICT(issue_uid) DO UPDATE SET
			  project_uid = excluded.project_uid,
			  content = excluded.content,
			  content_revision = excluded.content_revision`,
				issue.UID, issue.ProjectUID, embedding.EmbedText(issue.Title, issue.Body), issue.ContentRevision)
			if err != nil {
				return changed, fmt.Errorf("vector: upsert mirror row %s: %w", issue.UID, err)
			}
			if n, err := res.RowsAffected(); err == nil {
				changed += int(n)
			}
		}
		return changed, nil
	})
	if err != nil {
		return changed, err
	}
	for batch := range slices.Chunk(stale, mirrorPageSize) {
		if err := ix.pruneMirror(ctx, ix.documentStore, batch); err != nil {
			return changed, err
		}
		changed += len(batch)
	}
	return changed, nil
}

// pruneMirror removes the mirror rows for uids and their vectors in every
// generation as one transaction.
func (ix *Index) pruneMirror(ctx context.Context, docs documentStore, uids []string) error {
	remove := `DELETE FROM issue_mirror WHERE issue_uid = ?`
	if docs.prefix == commentVectorsPrefix {
		remove = `DELETE FROM comment_mirror WHERE comment_uid = ?`
	}
	tx, err := ix.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("vector: begin mirror delete: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, uid := range uids {
		// DeleteVectorsTx reads before it writes. Deleting the row first takes
		// the write lock, so another writer cannot commit in between and fail
		// the transaction with SQLITE_BUSY.
		if _, err := tx.ExecContext(ctx, remove, uid); err != nil {
			return fmt.Errorf("vector: delete mirror row %s: %w", uid, err)
		}
		if err := docs.store.DeleteVectorsTx(ctx, tx, uid); err != nil {
			return fmt.Errorf("vector: delete vectors for %s: %w", uid, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("vector: commit mirror delete: %w", err)
	}
	return nil
}

type mirrorKey struct {
	revision   int64
	projectUID string
}

// loadMirrorKeys closes the read before either backend starts writing.
func loadMirrorKeys(ctx context.Context, queryer sqlquery.Queryer, query string) (map[string]mirrorKey, error) {
	rows, err := queryer.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	known := make(map[string]mirrorKey)
	for rows.Next() {
		var uid string
		var key mirrorKey
		if err := rows.Scan(&uid, &key.revision, &key.projectUID); err != nil {
			return nil, fmt.Errorf("scan mirror key: %w", err)
		}
		known[uid] = key
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close mirror keys: %w", err)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate mirror keys: %w", err)
	}
	return known, nil
}

// Fetch text and its revision together, only for rows admitted by syncMirror.
func loadMirrorIssues(ctx context.Context, store db.Storage, page []db.IssueContentRevision) ([]db.Issue, error) {
	uids := make([]string, len(page))
	for i, issue := range page {
		uids[i] = issue.UID
	}
	byUID, err := store.IssuesByUIDs(ctx, uids, db.IncludeDeletedNo)
	if err != nil {
		return nil, err
	}
	// Leave issues that disappeared or moved since admission for the next pass.
	issues := make([]db.Issue, 0, len(byUID))
	for _, key := range page {
		if issue, ok := byUID[key.UID]; ok && issue.ProjectUID == key.ProjectUID {
			issues = append(issues, issue)
		}
	}
	return issues, nil
}

func issueMirrorKey(ic db.IssueContentRevision) (int64, string, mirrorKey) {
	return ic.ID, ic.UID, mirrorKey{revision: ic.ContentRevision, projectUID: ic.ProjectUID}
}

// syncMirror consumes known as it pages the live feed. Leftovers are safe to
// remove only after every page has been read successfully.
func syncMirror[T any](ctx context.Context, list func(context.Context, int64, int) ([]T, error), identify func(T) (int64, string, mirrorKey), known map[string]mirrorKey, allowed func(context.Context, string) (bool, error), upsert func([]T) (int, error)) (changed int, leftovers []string, err error) {
	var afterID int64
	for {
		page, err := list(ctx, afterID, mirrorPageSize)
		if err != nil {
			return changed, nil, fmt.Errorf("vector: list mirror content: %w", err)
		}
		if len(page) == 0 {
			break
		}
		projects := make(map[string]bool)
		var updates []T
		for _, doc := range page {
			id, uid, current := identify(doc)
			afterID = id
			if allowed != nil {
				ok, seen := projects[current.projectUID]
				if !seen {
					ok, err = allowed(ctx, current.projectUID)
					if err != nil {
						return changed, nil, fmt.Errorf("vector: check project eligibility: %w", err)
					}
					projects[current.projectUID] = ok
				}
				if !ok {
					continue
				}
			}
			key, exists := known[uid]
			delete(known, uid)
			if exists && key == current {
				continue
			}
			updates = append(updates, doc)
		}
		if len(updates) > 0 {
			n, err := upsert(updates)
			changed += n
			if err != nil {
				return changed, nil, err
			}
		}
	}
	for uid := range known {
		leftovers = append(leftovers, uid)
	}
	return changed, leftovers, nil
}
