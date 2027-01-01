package pgstore

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"time"

	"go.kenn.io/kata/internal/db"
)

// BeginKeyedRead pins all evidence reads to one PostgreSQL snapshot.
func (s *Store) BeginKeyedRead(ctx context.Context) (*sql.Tx, error) {
	return s.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
}

// KeyedCreateProjection resolves the event, its currently visible issue and
// the current binding on the caller's transaction.
func (s *Store) KeyedCreateProjection(ctx context.Context, tx *sql.Tx, projectID int64, eventUID string) (db.Event, db.Issue, db.FederationBinding, error) {
	var issue db.Issue
	var binding db.FederationBinding
	event, err := scanEvent(tx.QueryRowContext(ctx,
		eventSelect+` WHERE e.project_id=$1 AND e.uid=$2 AND e.type='issue.created'`, projectID, eventUID))
	if err != nil {
		return event, issue, binding, err
	}
	if event.IssueUID == nil {
		return event, issue, binding, db.ErrNotFound
	}
	issue, err = eventIssueByUID(ctx, tx, *event.IssueUID)
	if err != nil {
		return event, issue, binding, err
	}
	binding, err = scanFederationBinding(tx.QueryRowContext(ctx,
		federationBindingSelect+` WHERE project_id=$1`, projectID))
	return event, issue, binding, err
}

// KeyedCreateReceiptSet distinguishes no match, one match and ambiguity.
// The caller supplies its admission transaction.
func (s *Store) KeyedCreateReceiptSet(ctx context.Context, tx db.Transaction, projectID int64, key string, since time.Time) (int64, string, error) {
	var n int64
	var eventUID string
	err := tx.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(MIN(uid),'') FROM (
 SELECT uid FROM events WHERE project_id=$1 AND type='issue.created'
 AND left(payload::jsonb ->> 'idempotency_key',256)=left($2::text,256)
 AND payload::jsonb ->> 'idempotency_key'=$2 AND created_at >= $3 LIMIT 2
 ) receipts`, projectID, key, formatStoredTime(since)).Scan(&n, &eventUID)
	return n, eventUID, err
}

// LookupIdempotency finds the newest recent issue.created event carrying key.
func (s *Store) LookupIdempotency(
	ctx context.Context,
	projectID int64,
	key string,
	since time.Time,
) (*db.IdempotencyMatch, error) {
	return s.LookupIssueMutationIdempotency(ctx, projectID, "issue.created", key, since)
}

// LookupIssueMutationIdempotency finds the newest recent issue event of the
// requested type carrying key.
func (s *Store) LookupIssueMutationIdempotency(
	ctx context.Context,
	projectID int64,
	eventType string,
	key string,
	since time.Time,
) (*db.IdempotencyMatch, error) {
	return s.lookupIssueMutationIdempotency(ctx, "e.project_id", projectID, eventType, key, since)
}

// LookupIssueMutationIdempotencyByIssue finds a receipt regardless of which
// project the issue belonged to when the mutation committed.
func (s *Store) LookupIssueMutationIdempotencyByIssue(
	ctx context.Context, issueUID, eventType, key string, since time.Time,
) (*db.IdempotencyMatch, error) {
	return s.lookupIssueMutationIdempotency(ctx, "e.issue_uid", issueUID, eventType, key, since)
}

// issueMutationIdempotencyQuery selects the newest keyed receipt of one event
// type within a scope. scopeColumn is supplied only by the two fixed internal
// wrappers above. The event type is written into the statement rather than
// bound, so a generic prepared plan can still prove the partial-index
// predicate. The project-scoped form reads idx_events_idempotency for
// issue.created and idx_events_close_idempotency for issue.closed, so a new key
// does not read the project's whole history. The close index holds the key's
// first 256 characters, which bounds its entries whatever the key length
// without depending on a digest function a FIPS build may disable; the full
// equality keeps the match exact.
func issueMutationIdempotencyQuery(scopeColumn, eventType string) (string, error) {
	typeLiteral, err := db.IdempotentMutationTypeLiteral(eventType)
	if err != nil {
		return "", err
	}
	return eventSelect + ` WHERE e.type = ` + typeLiteral + `
	      AND ` + scopeColumn + ` = $1
	      AND left(e.payload::jsonb ->> 'idempotency_key', 256) = left($2::text, 256)
	      AND e.payload::jsonb ->> 'idempotency_key' = $2
	      AND e.created_at >= $3
	      ORDER BY e.id DESC LIMIT 1`, nil
}

func (s *Store) lookupIssueMutationIdempotency(
	ctx context.Context, scopeColumn string, scopeValue any, eventType, key string, since time.Time,
) (*db.IdempotencyMatch, error) {
	query, err := issueMutationIdempotencyQuery(scopeColumn, eventType)
	if err != nil {
		return nil, err
	}
	event, err := scanEvent(s.QueryRowContext(ctx, query, scopeValue, key, formatStoredTime(since)))
	if errors.Is(err, db.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// Collision detection must also find soft-deleted issues (spec §6).
	// Replicated receipts may only have a stable UID, not a local row ID.
	var issue db.Issue
	switch {
	case event.IssueID != nil:
		issue, err = s.IssueByID(ctx, *event.IssueID)
	case event.IssueUID != nil && *event.IssueUID != "":
		issue, err = s.IssueByUID(ctx, *event.IssueUID, db.IncludeDeletedYes)
	default:
		return nil, fmt.Errorf("idempotency match has no issue identity")
	}
	if err != nil {
		return nil, fmt.Errorf("read idempotency issue: %w", err)
	}
	var fingerprint sql.NullString
	if err := s.QueryRowContext(ctx,
		`SELECT payload::jsonb ->> 'idempotency_fingerprint' FROM events WHERE id = $1`, event.ID,
	).Scan(&fingerprint); err != nil {
		return nil, mapSQLError(err, nil)
	}
	return &db.IdempotencyMatch{
		IssueID: issue.ID, IssueUID: issue.UID, IssueShortID: issue.ShortID,
		Fingerprint: fingerprint.String, Event: event,
	}, nil
}

// LookupCommentIdempotency finds the newest recent issue.commented event on
// issueUID carrying key and returns the comment that event created.
func (s *Store) LookupCommentIdempotency(
	ctx context.Context,
	issueUID string,
	key string,
	since time.Time,
) (*db.CommentIdempotencyMatch, error) {
	tx, err := s.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	query := eventSelect + ` WHERE e.type = 'issue.commented'
      AND e.issue_uid = $1
      AND e.payload::jsonb ->> 'idempotency_key' = $2
      AND e.created_at >= $3
      ORDER BY e.id DESC LIMIT 1`
	event, err := scanEvent(tx.QueryRowContext(ctx, query, issueUID, key, formatStoredTime(since)))
	if errors.Is(err, db.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if event.IssueUID == nil || *event.IssueUID == "" {
		return nil, fmt.Errorf("comment idempotency match has no issue identity")
	}
	var payload struct {
		CommentUID  string `json:"comment_uid"`
		Fingerprint string `json:"idempotency_fingerprint"`
	}
	if err := json.Unmarshal([]byte(event.Payload), &payload); err != nil {
		return nil, fmt.Errorf("decode comment idempotency payload: %w", err)
	}
	// Resolve the receiver-local issue row on the same transaction snapshot.
	comment, err := scanComment(tx.QueryRowContext(ctx,
		commentSelect+` WHERE issue_id = COALESCE($1, (SELECT id FROM issues WHERE uid = $2)) AND uid = $3`, event.IssueID, *event.IssueUID, payload.CommentUID))
	if err != nil {
		return nil, fmt.Errorf("comment idempotency match comment: %w", err)
	}
	if err := db.HydrateCommentDisplays(ctx, tx.QueryContext, []*db.Comment{&comment}, dollarPlaceholder, db.PostgresCommentUIDExpr); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &db.CommentIdempotencyMatch{
		Comment: comment, IssueUID: *event.IssueUID,
		Fingerprint: payload.Fingerprint, Event: event,
	}, nil
}
