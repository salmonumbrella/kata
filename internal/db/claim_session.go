package db

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"time"
)

// ReadClaimSession matches the materialized expiry, since a replicated event
// can arrive out of order and need not have a local issue_id.
func ReadClaimSession(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, issue Issue) (string, error) {
	if issue.AssignmentExpiresOn == nil {
		return "", nil
	}
	rows, err := q.QueryContext(ctx, `SELECT payload FROM events WHERE issue_uid=$1
 AND type IN ('issue.assigned','issue.assignment_renewed','issue.snapshot') ORDER BY id DESC`, issue.UID)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return "", err
		}
		var assignment struct {
			Expires time.Time `json:"assignment_expires_on"`
			Session string    `json:"claim_session"`
		}
		if err := json.Unmarshal(raw, &assignment); err != nil {
			return "", err
		}
		if assignment.Expires.Equal(*issue.AssignmentExpiresOn) {
			return assignment.Session, nil
		}
	}
	return "", rows.Err()
}

// SessionForClaim checks a same-owner claim before expiry cleanup or any
// other write. Only a timed takeover can replace a known live session.
func SessionForClaim(ctx context.Context, tx *sql.Tx, issue Issue, p ClaimOwnerParams) (string, error) {
	if issue.Owner == nil || *issue.Owner != p.Actor || issue.AssignmentExpiresOn == nil {
		return "", nil
	}
	session, err := ReadClaimSession(ctx, tx, issue)
	if err != nil || session == "" {
		return "", err
	}
	if !issue.AssignmentExpiresOn.After(p.Now) {
		if p.Session != "" && p.TTL == 0 {
			var spoke bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM federation_bindings WHERE project_id=$1 AND role='spoke' AND enabled=1)`, issue.ProjectID).Scan(&spoke); err != nil {
				return "", err
			}
			if spoke {
				return session, ErrAlreadyAssigned
			}
		}
		return "", nil
	}
	if p.Session != "" && p.Session != session && !(p.Force && p.TTL > 0) {
		return session, ErrAlreadyAssigned
	}
	return session, nil
}

// CheckRelease checks the current owner and session in the unassign transaction.
func CheckRelease(ctx context.Context, tx *sql.Tx, issue Issue, p UpdateOwnerParams) error {
	if p.ExpectedSession == "" {
		return nil
	}
	if issue.Owner == nil || *issue.Owner != p.Actor || issue.AssignmentExpiresOn == nil {
		return ErrClaimNotHeld
	}
	session, err := ReadClaimSession(ctx, tx, issue)
	if err != nil {
		return err
	}
	if session != p.ExpectedSession || !issue.AssignmentExpiresOn.After(ClaimNow(time.Time{})) {
		return ErrClaimNotHeld
	}
	return nil
}
