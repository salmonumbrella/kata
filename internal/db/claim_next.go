package db

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"time"
)

// ClaimNextMetadataPrefix identifies project-lifetime receipts in full backups.
const ClaimNextMetadataPrefix = "claim_next."

// ErrClaimNextUnsupported indicates that readiness cannot be decided locally.
var ErrClaimNextUnsupported = errors.New("claim-next requires an unrestricted caller and a non-federated project")

// ClaimNextReceiptKey scopes a hashed key to the immutable project identity.
func ClaimNextReceiptKey(projectUID, key string) string {
	return fmt.Sprintf("%s%s.%x", ClaimNextMetadataPrefix, projectUID, sha256.Sum256([]byte(key)))
}

type claimNextReceipt struct {
	Fingerprint string `json:"fingerprint"`
	IssueUID    string `json:"issue_uid"`
}

// Lock serializes equal keys across transaction retries, including empty queues.
func (p ClaimNextReadyParams) Lock(ctx context.Context, store Storage) (func() error, error) {
	key := p.IdempotencyKey
	if key != "" {
		key = "claim-next\x00" + key
	}
	return store.AcquireIdempotencyLock(ctx, p.ProjectID, key)
}

// ReadyQuery is the common read surface for ready lists and transactional selection.
type ReadyQuery interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// ClaimNextReadyTx keeps the readiness decision, assignment and receipt in the
// same writer transaction. A replay returns only the recorded UID so the caller
// can recheck the issue's current project and visibility before hydration.
func ClaimNextReadyTx(ctx context.Context, tx *sql.Tx, p ClaimNextReadyParams,
	ready func(context.Context, ReadyQuery, int64, int, ReadyIssuesFilter) ([]Issue, error),
	claim func(context.Context, *sql.Tx, ClaimOwnerParams) (ClaimResult, error),
) (ClaimNextResult, error) {
	var result ClaimNextResult
	if p.TTL < time.Minute || p.TTL > 24*time.Hour {
		return result, errors.New("claim-next requires a TTL between 1m and 24h")
	}
	var uid string
	var federated bool
	err := tx.QueryRowContext(ctx, `SELECT p.uid, EXISTS (
		SELECT 1 FROM federation_bindings b WHERE b.project_id=p.id AND b.enabled=1
	) FROM projects p WHERE p.id=$1 AND p.deleted_at IS NULL`, p.ProjectID).Scan(&uid, &federated)
	if errors.Is(err, sql.ErrNoRows) {
		return result, ErrNotFound
	}
	if err != nil {
		return result, err
	}
	if _, restricted := AuthorizedProjects(ctx); restricted || federated {
		return result, ErrClaimNextUnsupported
	}
	var key string
	receipt := claimNextReceipt{Fingerprint: p.Fingerprint}
	if p.IdempotencyKey != "" {
		key = ClaimNextReceiptKey(uid, p.IdempotencyKey)
		var value string
		err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, key).Scan(&value)
		if err == nil {
			var previous claimNextReceipt
			if err := json.Unmarshal([]byte(value), &previous); err != nil {
				return result, err
			}
			if previous.Fingerprint != p.Fingerprint {
				return ClaimNextResult{Mismatch: true}, nil
			}
			return ClaimNextResult{Reused: true, ReplayUID: previous.IssueUID}, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return result, err
		}
	}
	if p.Now.IsZero() {
		p.Now = time.Now()
	}
	issues, err := ready(ctx, tx, p.ProjectID, 1, ReadyIssuesFilter{At: p.Now, PriorityFirst: true, Unowned: true,
		Labels: p.Labels, ExcludeLabels: p.ExcludeLabels, DefaultTimezone: p.DefaultTimezone})
	if err != nil {
		return result, err
	}
	if len(issues) > 0 {
		claimed, err := claim(ctx, tx, ClaimOwnerParams{IssueID: issues[0].ID, Actor: p.Actor, TTL: p.TTL, Now: p.Now, IfUnowned: true})
		if err != nil {
			return result, err
		}
		result.Issue, result.Events = &claimed.Issue, claimed.Events
		receipt.IssueUID = claimed.Issue.UID
	}
	if key != "" {
		value, err := json.Marshal(receipt)
		if err != nil {
			return ClaimNextResult{}, err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES($1,$2)`, key, string(value)); err != nil {
			return ClaimNextResult{}, err
		}
	}
	return result, nil
}
