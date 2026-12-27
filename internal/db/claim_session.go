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
		session, _, err := ReadClaimSession(ctx, q, issue)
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
func ReadClaimSession(ctx context.Context, q sqlquery.Queryer, issue Issue) (string, bool, error) {
	if issue.AssignmentExpiresOn == nil {
		return "", false, nil
	}
	rows, err := q.QueryContext(ctx, `SELECT type, payload FROM events WHERE issue_uid=$1
 AND type IN ('issue.assigned','issue.assignment_renewed','issue.snapshot','issue.restated')
 ORDER BY hlc_physical_ms DESC, hlc_counter DESC, origin_instance_uid DESC, uid DESC`, issue.UID)
	if err != nil {
		return "", false, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var eventType string
		var raw []byte
		if err := rows.Scan(&eventType, &raw); err != nil {
			return "", false, err
		}
		var assignment struct {
			Expires      time.Time `json:"assignment_expires_on"`
			Session      string    `json:"claim_session"`
			WithChildren bool      `json:"claim_with_children"`
		}
		if err := json.Unmarshal(raw, &assignment); err != nil {
			return "", false, err
		}
		// Older copies can omit the session. An assignment or renewal
		// without one is authoritative even if an expiry was reused.
		if assignment.Session == "" && (eventType == "issue.snapshot" || eventType == "issue.restated") {
			continue
		}
		if assignment.Expires.Equal(*issue.AssignmentExpiresOn) {
			return assignment.Session, assignment.WithChildren, nil
		}
	}
	return "", false, rows.Err()
}

// SessionForClaim returns the session of the claimant's own live claim. Under
// any owner name, only a timed takeover can replace another session's claim.
func SessionForClaim(ctx context.Context, tx *sql.Tx, issue Issue, p ClaimOwnerParams) (string, bool, error) {
	if p.RequireSession {
		if p.Session == "" || p.Actor == "" || p.Force || p.TTL <= 0 {
			return "", false, ErrClaimNotHeld
		}
		if !p.IfUnowned {
			// The stores expire claims at p.Now. Recheck the clock after
			// reading the session and its reservation under the write lock.
			if issue.AssignmentExpiresOn == nil || !issue.AssignmentExpiresOn.After(p.Now) {
				return "", false, ErrClaimNotHeld
			}
			reserve, err := heldClaimReservation(ctx, tx, issue, HeldClaim{Owner: p.Actor, Session: p.Session})
			if err != nil {
				return "", false, err
			}
			return p.Session, reserve, nil
		}
	}
	if issue.Owner == nil || issue.AssignmentExpiresOn == nil || !issue.AssignmentExpiresOn.After(p.Now) {
		return "", false, nil
	}
	session, reserve, err := ReadClaimSession(ctx, tx, issue)
	if err != nil || session == "" {
		return "", false, err
	}
	if p.Session != "" && p.Session != session && (!p.Force || p.TTL <= 0) {
		return session, false, ErrAlreadyAssigned
	}
	if *issue.Owner != p.Actor {
		return "", false, nil
	}
	return session, reserve && (p.Session == "" || p.Session == session), nil
}

// CheckHeldClaim verifies the timed assignment inside the write transaction.
func CheckHeldClaim(ctx context.Context, tx *sql.Tx, issue Issue, p HeldClaim) error {
	if p.Session == "" {
		return nil
	}
	_, err := heldClaimReservation(ctx, tx, issue, p)
	return err
}

// heldClaimReservation verifies a session and reports whether its live claim reserves descendants.
func heldClaimReservation(ctx context.Context, tx *sql.Tx, issue Issue, p HeldClaim) (bool, error) {
	if issue.Owner == nil || (p.Owner != "" && *issue.Owner != p.Owner) || issue.AssignmentExpiresOn == nil {
		return false, ErrClaimNotHeld
	}
	session, reserve, err := ReadClaimSession(ctx, tx, issue)
	if err != nil {
		return false, err
	}
	now := ClaimNow(time.Time{})
	if session != p.Session || !issue.AssignmentExpiresOn.After(now) || (p.HubExpiresOn != nil && !p.HubExpiresOn.After(now)) {
		return false, ErrClaimNotHeld
	}
	return reserve, nil
}

// Reservations groups live epic UIDs by whether the caller holds the claim.
// Walk from every other holder's epic, stopping at any of the caller's epics.
type Reservations struct{ Mine, Others []string }

// ReadReservations uses the ready query's clock and transaction.
func ReadReservations(ctx context.Context, q sqlquery.Queryer, filter ReadyIssuesFilter, at string) (Reservations, error) {
	var r Reservations
	if !filter.Unowned {
		return r, nil
	}
	query := sqlquery.Query{SQL: `SELECT uid, assignment_expires_on FROM issues
 WHERE assignment_expires_on > $1 AND deleted_at IS NULL
 AND EXISTS (SELECT 1 FROM links l WHERE l.to_issue_id = issues.id AND l.type = 'parent')`, Args: []any{at}}
	// Close the candidate rows before reading events on the same connection.
	issues, err := query.All(ctx, q, func(rows *sql.Rows) (Issue, error) {
		var i Issue
		i.AssignmentExpiresOn = new(time.Time)
		err := rows.Scan(&i.UID, CronTime{Target: i.AssignmentExpiresOn})
		return i, err
	})
	if err != nil {
		return r, err
	}
	for _, i := range issues {
		session, reserve, err := ReadClaimSession(ctx, q, i)
		if err != nil {
			return r, err
		}
		if !reserve {
			continue
		}
		if session == filter.ClaimSession {
			r.Mine = append(r.Mine, i.UID)
		} else {
			r.Others = append(r.Others, i.UID)
		}
	}
	return r, nil
}
