package db

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"time"

	"go.kenn.io/kit/search/sqlquery"
)

// FilterClaimSession applies the limit after matching the ordered candidates.
// The current assignment's session lives in the event log.
func FilterClaimSession(ctx context.Context, q sqlquery.Queryer, issues []Issue, p ListIssuesParams) ([]Issue, error) {
	if p.ClaimSession == "" {
		return issues, nil
	}
	now := ClaimNow(time.Time{})
	out := issues[:0]
	for _, issue := range issues {
		if !issue.AssignmentExpiresOn.After(now) {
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
func ReadClaimSession(ctx context.Context, q sqlquery.Queryer, issue Issue) (string, error) {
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
	if p.RequireSession {
		if p.Session == "" || p.Actor == "" || p.Force || p.TTL < time.Minute || p.TTL > 24*time.Hour {
			return "", ErrClaimNotHeld
		}
		if !p.IfUnowned {
			// The stores expire claims at p.Now. CheckHeldClaim also checks
			// the clock after reading the session under the write lock.
			if issue.AssignmentExpiresOn == nil || !issue.AssignmentExpiresOn.After(p.Now) {
				return "", ErrClaimNotHeld
			}
			if err := CheckHeldClaim(ctx, tx, issue, HeldClaim{Owner: p.Actor, Session: p.Session}); err != nil {
				return "", err
			}
			return p.Session, nil
		}
	}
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

// CheckHeldClaim verifies the timed assignment inside the write transaction.
func CheckHeldClaim(ctx context.Context, tx *sql.Tx, issue Issue, p HeldClaim) error {
	if p.Session == "" {
		return nil
	}
	if issue.Owner == nil || (p.Owner != "" && *issue.Owner != p.Owner) || issue.AssignmentExpiresOn == nil {
		return ErrClaimNotHeld
	}
	session, err := ReadClaimSession(ctx, tx, issue)
	if err != nil {
		return err
	}
	now := ClaimNow(time.Time{})
	if session != p.Session || !issue.AssignmentExpiresOn.After(now) || (p.HubExpiresOn != nil && !p.HubExpiresOn.After(now)) {
		return ErrClaimNotHeld
	}
	return nil
}
