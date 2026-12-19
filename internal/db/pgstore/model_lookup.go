package pgstore

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"go.kenn.io/kata/internal/db"
)

// ClaimModelLookup claims one due entry for the given archive identity.
// SKIP LOCKED allows independent workers to make progress concurrently.
func (s *Store) ClaimModelLookup(ctx context.Context, archive, principal string, lease time.Duration) (*db.ModelLookupClaim, error) {
	if archive == "" || principal == "" || lease < time.Millisecond {
		return nil, errors.New("invalid lookup claim parameters")
	}
	var token [32]byte
	if _, err := rand.Read(token[:]); err != nil {
		return nil, err
	}
	claim := &db.ModelLookupClaim{Token: hex.EncodeToString(token[:])}
	err := s.QueryRowContext(ctx, `WITH candidate AS MATERIALIZED (
 SELECT e.id FROM events e WHERE e.model_lookup_due <= to_char(clock_timestamp() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"')
 AND e.model_lookup::jsonb->>'state' = 'pending' AND e.model_lookup::jsonb->>'archive_id' = $1 AND e.model_lookup::jsonb->>'principal' = $2
 AND e.model_lookup::jsonb->>'queued_at' > to_char((clock_timestamp() - interval '24 hours') AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"')
 ORDER BY e.model_lookup_due, e.id FOR UPDATE OF e SKIP LOCKED LIMIT 1),
 clock AS MATERIALIZED (SELECT clock_timestamp() AS now FROM candidate)
 UPDATE events e SET model_lookup = (e.model_lookup::jsonb || jsonb_build_object('claim', jsonb_build_object('token', $3::text, 'until', to_char((c.now + $4::bigint * interval '1 millisecond') AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"'))))::text,
 model_lookup_due = to_char((c.now + $4::bigint * interval '1 millisecond') AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"')
 FROM candidate, clock c WHERE e.id = candidate.id
 AND e.model_lookup_due <= to_char(c.now AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"')
 AND e.model_lookup::jsonb->>'queued_at' > to_char((c.now - interval '24 hours') AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"')
 AND COALESCE(e.model_lookup::jsonb#>>'{claim,until}', '') <= to_char(c.now AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"')
 RETURNING e.uid, e.model_lookup`, archive, principal, claim.Token, lease.Milliseconds()).Scan(&claim.UID, &claim.Request)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("claim model lookup: %w", err)
	}
	return claim, nil
}

// GuardModelLookup checks a claim immediately before dispatch; network I/O must
// happen outside a transaction and completion is separately fenced.
func (s *Store) GuardModelLookup(ctx context.Context, uid, token string) (bool, error) {
	var ok bool
	err := s.QueryRowContext(ctx, `WITH locked AS MATERIALIZED (SELECT * FROM events WHERE uid=$1 FOR UPDATE), clock AS MATERIALIZED (SELECT clock_timestamp() AS now FROM locked) SELECT EXISTS(SELECT 1 FROM locked e, clock c WHERE e.uid=$1 AND e.model_lookup::jsonb->>'state'='pending' AND e.model_lookup::jsonb#>>'{claim,token}'=$2 AND e.model_lookup::jsonb#>>'{claim,until}' > to_char(c.now AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"') AND e.model_lookup::jsonb->>'queued_at' > to_char((c.now - interval '24 hours') AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"'))`, uid, token).Scan(&ok)
	return ok, err
}

// FinishModelLookup stores a verified result or a terminal unavailable reason.
func (s *Store) FinishModelLookup(ctx context.Context, uid, token, state, reason, model, harness, matchedBy string) (bool, error) {
	state, model, err := db.NormalizeModelLookupResult(state, reason, model, harness, matchedBy)
	if err != nil {
		return false, err
	}
	return s.updateModelLookup(ctx, uid, token, state == "verified", `model_lookup = jsonb_build_object('state', $3::text, 'reason', $4::text)::text, model_lookup_due = NULL, model = NULLIF($5, ''), harness = NULLIF($6, ''), matched_by = NULLIF($7, '')`, state, reason, model, harness, matchedBy)
}

// RetryModelLookup releases a claim and schedules another attempt using store time.
func (s *Store) RetryModelLookup(ctx context.Context, uid, token string, delay time.Duration) (bool, error) {
	if delay < 0 {
		return false, errors.New("negative lookup retry delay")
	}
	return s.updateModelLookup(ctx, uid, token, false, `model_lookup = ((e.model_lookup::jsonb - 'claim') || jsonb_build_object('attempts', COALESCE((e.model_lookup::jsonb->>'attempts')::integer, 0) + 1))::text, model_lookup_due = to_char((c.now + $3::bigint * interval '1 millisecond') AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"')`, delay.Milliseconds())
}

func (s *Store) updateModelLookup(ctx context.Context, uid, token string, rotate bool, set string, args ...any) (bool, error) {
	tx, err := s.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	args = append([]any{uid, token}, args...)
	// #nosec G202 -- set is one of two constant assignments; values are bound.
	result, err := tx.ExecContext(ctx, `WITH locked AS MATERIALIZED (SELECT id FROM events WHERE uid=$1 FOR UPDATE), clock AS MATERIALIZED (SELECT clock_timestamp() AS now FROM locked) UPDATE events e SET `+set+` FROM locked, clock c WHERE e.id=locked.id AND e.uid=$1 AND e.model_lookup::jsonb->>'state'='pending' AND e.model_lookup::jsonb#>>'{claim,token}'=$2 AND e.model_lookup::jsonb#>>'{claim,until}' > to_char(c.now AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"') AND e.model_lookup::jsonb->>'queued_at' > to_char((c.now - interval '24 hours') AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"')`, args...)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if n == 1 && rotate {
		if err := rotateAttributionGeneration(ctx, tx); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return n == 1, nil
}

// ExpireModelLookups scrubs identifiers even when a worker holds a lease.
func (s *Store) ExpireModelLookups(ctx context.Context) (int64, error) {
	result, err := s.ExecContext(ctx, `WITH locked AS MATERIALIZED (SELECT id FROM events WHERE model_lookup::jsonb->>'state'='pending' FOR UPDATE), clock AS MATERIALIZED (SELECT clock_timestamp() AS now FROM (SELECT count(*) FROM locked) held) UPDATE events e SET model_lookup = '{"state":"unavailable","reason":"expired"}', model_lookup_due = NULL FROM locked, clock c WHERE e.id=locked.id AND e.model_lookup::jsonb->>'state'='pending' AND e.model_lookup::jsonb->>'queued_at' <= to_char((c.now - interval '24 hours') AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"')`)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// rotateAttributionGeneration commits with the verified labels it invalidates.
func rotateAttributionGeneration(ctx context.Context, tx *sql.Tx) error {
	var token [32]byte
	if _, err := rand.Read(token[:]); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO meta (key, value) VALUES ($1, $2) ON CONFLICT (key) DO UPDATE SET value=excluded.value`, db.LocalAttributionGenerationMetaKey, hex.EncodeToString(token[:]))
	return err
}
