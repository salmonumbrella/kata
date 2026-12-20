package sqlitestore

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"time"

	"go.kenn.io/kata/internal/db"
)

// ReadCommentGraph captures visible comments and endpoint evidence together.
func (d *Store) ReadCommentGraph(ctx context.Context, query db.CommentGraphQuery) (db.CommentGraphData, error) {
	tx, err := d.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return db.CommentGraphData{}, err
	}
	defer func() { _ = tx.Rollback() }()

	requestedAllowed := query.AllowedIssueIDs
	ctx, err = commentAttributionAuthority(ctx, tx, query.IssueScope, requestedAllowed)
	if err != nil {
		return db.CommentGraphData{}, err
	}

	if query.IssueScope != nil {
		scopeIDs, err := readIssueScopeIDs(ctx, tx, query.IssueScope, nil)
		if err != nil {
			return db.CommentGraphData{}, err
		}
		query.AllowedIssueIDs = db.CommentGraphIntersectIDs(scopeIDs, requestedAllowed)
		if query.IncludeDeletedSourceIssueID > 0 &&
			(requestedAllowed == nil || db.CommentGraphContainsID(requestedAllowed, query.IncludeDeletedSourceIssueID)) {
			allowed, err := db.CommentGraphDeletedSourceInScope(ctx, tx, query.IncludeDeletedSourceIssueID,
				query.ProjectID, *query.IssueScope, func(_ int) string { return "?" })
			if err != nil {
				return db.CommentGraphData{}, err
			}
			if allowed {
				query.AllowedIssueIDs = db.CommentGraphAddID(query.AllowedIssueIDs, query.IncludeDeletedSourceIssueID)
			}
		}
	} else if requestedAllowed != nil {
		query.AllowedIssueIDs = requestedAllowed
		if query.IncludeDeletedSourceIssueID > 0 && db.CommentGraphContainsID(requestedAllowed, query.IncludeDeletedSourceIssueID) {
			query.AllowedIssueIDs = db.CommentGraphAddID(query.AllowedIssueIDs, query.IncludeDeletedSourceIssueID)
		}
	}

	data, err := db.ReadCommentGraphTx(ctx, tx, query,
		func(int) string { return "?" },
		func(value string) (time.Time, error) { return time.Parse(time.RFC3339Nano, value) },
		db.SQLiteCommentReplyTargetUIDExpr, db.SQLiteCommentUIDExpr,
		strings.ReplaceAll(commentAttributionColumn, "comments.", "c."),
		commentGraphAllowedIssueIDs,
	)
	if err != nil {
		return data, err
	}
	if err := tx.Commit(); err != nil {
		return db.CommentGraphData{}, err
	}
	return data, nil
}

// commentGraphAllowedIssueIDs binds the allowlist as one JSON array so scope
// size cannot exceed SQLite's variable limit.
func commentGraphAllowedIssueIDs(ids []int64, bind func(any) string) (string, bool) {
	predicate, args := uiSQLiteIssueAllowlist("i.id", ids)
	for _, arg := range args {
		bind(arg)
	}
	return predicate, true
}

func commentAttributionAuthority(ctx context.Context, tx *sql.Tx, issueScope *db.APITokenScope, requestedAllowed []int64) (context.Context, error) {
	// Resolve scoped membership once in the same snapshot as the graph and events.
	var attributionMembers map[string]bool
	if issueScope != nil {
		members, err := readIssueScopedMembers(ctx, tx, *issueScope)
		if err != nil {
			return ctx, err
		}
		attributionMembers = make(map[string]bool, len(members))
		for _, member := range members {
			attributionMembers[member.UID] = true
		}
	}
	ctx = db.WithCommentAttributionAuthority(ctx, func(ctx context.Context, tx *sql.Tx, projectUID, issueUID string) (bool, error) {
		if allowed, restricted := db.AuthorizedProjects(ctx); restricted {
			if !slices.Contains(allowed, projectUID) {
				return false, nil
			}
		}
		if attributionMembers != nil && !attributionMembers[issueUID] {
			return false, nil
		}
		var currentProject string
		var issueID int64
		err := tx.QueryRowContext(ctx, `SELECT i.id, p.uid FROM issues i JOIN projects p ON p.id=i.project_id WHERE i.uid=$1 AND i.deleted_at IS NULL AND p.deleted_at IS NULL`, issueUID).Scan(&issueID, &currentProject)
		if err == sql.ErrNoRows {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if requestedAllowed != nil && !db.CommentGraphContainsID(requestedAllowed, issueID) {
			return false, nil
		}
		if allowed, restricted := db.AuthorizedProjects(ctx); restricted && !slices.Contains(allowed, currentProject) {
			return false, nil
		}
		for _, uid := range []string{projectUID, currentProject} {
			if err := db.CheckProjectAccessReadTransaction(ctx, tx, uid); err != nil {
				if db.IsProjectAccessDenied(err) {
					return false, nil
				}
				return false, err
			}
		}
		return true, nil
	})

	return ctx, nil
}
