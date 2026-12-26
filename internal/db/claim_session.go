package db

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"time"
)

type claimSessionQuery interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// FilterClaimSession applies the limit after matching the ordered candidates.
// The current assignment's session lives in the event log.
func FilterClaimSession(ctx context.Context, q claimSessionQuery, issues []Issue, p ListIssuesParams) ([]Issue, error) {
	if p.ClaimSession == "" {
		return issues, nil
	}
	now := ClaimNow(time.Time{})
	out := issues[:0]
	for _, issue := range issues {
		if issue.AssignmentExpiresOn == nil || !issue.AssignmentExpiresOn.After(now) {
			continue
		}
		session, err := ReadClaimSession(ctx, q, issue)
		if err != nil {
			return nil, err
		}
		if session == p.ClaimSession {
			out = append(out, issue)
			if len(out) == p.Limit {
				break
			}
		}
	}
	return out, nil
}

// ReadClaimSession matches the materialized expiry in reverse CompareClock order.
// Replicated events can arrive out of order and lack a local issue_id.
func ReadClaimSession(ctx context.Context, q claimSessionQuery, issue Issue) (string, error) {
	if issue.AssignmentExpiresOn == nil {
		return "", nil
	}
	rows, err := q.QueryContext(ctx, `SELECT type, payload FROM events WHERE issue_uid=$1
 AND type IN ('issue.assigned','issue.assignment_renewed','issue.snapshot','issue.restated')
 ORDER BY hlc_physical_ms DESC, hlc_counter DESC, origin_instance_uid DESC, uid DESC`, issue.UID)
	if err != nil {
		return "", err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var eventType string
		var raw []byte
		if err := rows.Scan(&eventType, &raw); err != nil {
			return "", err
		}
		var assignment struct {
			Expires time.Time `json:"assignment_expires_on"`
			Session string    `json:"claim_session"`
		}
		if err := json.Unmarshal(raw, &assignment); err != nil {
			return "", err
		}
		// Older copies can omit the session. An assignment or renewal
		// without one is authoritative even if an expiry was reused.
		if assignment.Session == "" && (eventType == "issue.snapshot" || eventType == "issue.restated") {
			continue
		}
		if assignment.Expires.Equal(*issue.AssignmentExpiresOn) {
			return assignment.Session, nil
		}
	}
	return "", rows.Err()
}

// SessionForClaim returns the session of the claimant's own live claim. Under
// any owner name, only a timed takeover can replace another session's claim.
func SessionForClaim(ctx context.Context, tx *sql.Tx, issue Issue, p ClaimOwnerParams) (string, error) {
	if issue.Owner == nil || issue.AssignmentExpiresOn == nil || !issue.AssignmentExpiresOn.After(p.Now) {
		return "", nil
	}
	session, err := ReadClaimSession(ctx, tx, issue)
	if err != nil || session == "" {
		return "", err
	}
	if p.Session != "" && p.Session != session && (!p.Force || p.TTL <= 0) {
		return session, ErrAlreadyAssigned
	}
	if *issue.Owner != p.Actor {
		return "", nil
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
