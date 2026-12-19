package sqlitestore

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"time"

	"go.kenn.io/kata/internal/db"
)

const lookupTimeLayout = "2006-01-02T15:04:05.000Z"

// ClaimModelLookup atomically leases one due request for the specified identity.
func (d *Store) ClaimModelLookup(ctx context.Context, archive, principal string, lease time.Duration) (*db.ModelLookupClaim, error) {
	if archive == "" || principal == "" || lease < time.Millisecond {
		return nil, errors.New("invalid model lookup claim")
	}
	var tokenBytes [32]byte
	if _, err := rand.Read(tokenBytes[:]); err != nil {
		return nil, err
	}
	token := hex.EncodeToString(tokenBytes[:])
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `UPDATE events SET id=id WHERE 0`); err != nil {
		return nil, err
	}
	now, err := modelLookupClockTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	stamp, cutoff, until := now.Format(lookupTimeLayout), now.Add(-24*time.Hour).Format(lookupTimeLayout), now.Add(lease).Format(lookupTimeLayout)
	var result db.ModelLookupClaim
	err = tx.QueryRowContext(ctx, `UPDATE events SET model_lookup=json_set(model_lookup, '$.claim', json_object('token', ?, 'until', ?)), model_lookup_due=? WHERE id=(SELECT id FROM events WHERE model_lookup_due <= ? AND json_valid(model_lookup) AND json_extract(model_lookup,'$.state')='pending' AND json_extract(model_lookup,'$.archive_id')=? AND json_extract(model_lookup,'$.principal')=? AND json_extract(model_lookup,'$.queued_at') > ? AND (json_extract(model_lookup,'$.claim.until') IS NULL OR json_extract(model_lookup,'$.claim.until') <= ?) ORDER BY model_lookup_due, id LIMIT 1) RETURNING uid, model_lookup`, token, until, until, stamp, archive, principal, cutoff, stamp).Scan(&result.UID, &result.Request)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	result.Token = token
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &result, nil
}

// GuardModelLookup checks that a claim is still eligible immediately before dispatch.
func (d *Store) GuardModelLookup(ctx context.Context, uid, token string) (bool, error) {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `UPDATE events SET id=id WHERE 0`); err != nil {
		return false, err
	}
	now, err := modelLookupClockTx(ctx, tx)
	if err != nil {
		return false, err
	}
	var exists int
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE uid=? AND json_valid(model_lookup) AND json_extract(model_lookup,'$.state')='pending' AND json_extract(model_lookup,'$.claim.token')=? AND json_extract(model_lookup,'$.claim.until')>? AND json_extract(model_lookup,'$.queued_at')>?)`, uid, token, now.Format(lookupTimeLayout), now.Add(-24*time.Hour).Format(lookupTimeLayout)).Scan(&exists)
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return exists != 0, nil
}

// FinishModelLookup fences a successful or unavailable result against the lease.
// A recorded result requires all three labels; unavailable results retain only reason.
func (d *Store) FinishModelLookup(ctx context.Context, uid, token, state, reason, model, harness, matchedBy string) (bool, error) {
	state, model, err := db.NormalizeModelLookupResult(state, reason, model, harness, matchedBy)
	if err != nil {
		return false, err
	}
	return d.updateModelLookup(ctx, uid, token, state == "verified", `model_lookup=json_object('state', ?, 'reason', ?), model_lookup_due=NULL, model=NULLIF(?,''), harness=NULLIF(?,''), matched_by=NULLIF(?,'')`, state, reason, model, harness, matchedBy)
}

// RetryModelLookup releases the lease and schedules another attempt.
func (d *Store) RetryModelLookup(ctx context.Context, uid, token string, delay time.Duration) (bool, error) {
	if delay < 0 {
		return false, errors.New("invalid retry delay")
	}
	return d.updateModelLookup(ctx, uid, token, false, `model_lookup=json_set(json_remove(model_lookup,'$.claim'),'$.attempts',coalesce(json_extract(model_lookup,'$.attempts'),0)+1), model_lookup_due=?`, delay)
}

func (d *Store) updateModelLookup(ctx context.Context, uid, token string, rotate bool, assignment string, args ...any) (bool, error) {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `UPDATE events SET id=id WHERE 0`); err != nil {
		return false, err
	}
	now, err := modelLookupClockTx(ctx, tx)
	if err != nil {
		return false, err
	}
	for i, arg := range args {
		if delay, ok := arg.(time.Duration); ok {
			args[i] = now.Add(delay).Format(lookupTimeLayout)
		}
	}
	args = append(args, uid, token, now.Format(lookupTimeLayout), now.Add(-24*time.Hour).Format(lookupTimeLayout))
	// #nosec G202 -- assignment is one of two constant SQL fragments; values are bound.
	result, err := tx.ExecContext(ctx, `UPDATE events SET `+assignment+` WHERE uid=? AND json_valid(model_lookup) AND json_extract(model_lookup,'$.state')='pending' AND json_extract(model_lookup,'$.claim.token')=? AND json_extract(model_lookup,'$.claim.until')>? AND json_extract(model_lookup,'$.queued_at')>?`, args...)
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

// ExpireModelLookups scrubs identifiers from pending requests older than 24 hours.
func (d *Store) ExpireModelLookups(ctx context.Context) (int64, error) {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `UPDATE events SET id=id WHERE 0`); err != nil {
		return 0, err
	}
	now, err := modelLookupClockTx(ctx, tx)
	if err != nil {
		return 0, err
	}
	result, err := tx.ExecContext(ctx, `UPDATE events SET model_lookup=json_object('state','unavailable','reason','expired'), model_lookup_due=NULL WHERE json_valid(model_lookup) AND json_extract(model_lookup,'$.state')='pending' AND json_extract(model_lookup,'$.queued_at')<=?`, now.Add(-24*time.Hour).Format(lookupTimeLayout))
	if err != nil {
		return 0, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return n, nil
}

// rotateAttributionGeneration commits with the verified labels it invalidates.
func rotateAttributionGeneration(ctx context.Context, tx interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}) error {
	var token [32]byte
	if _, err := rand.Read(token[:]); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO meta (key, value) VALUES (?, ?) ON CONFLICT (key) DO UPDATE SET value=excluded.value`, db.LocalAttributionGenerationMetaKey, hex.EncodeToString(token[:]))
	return err
}
