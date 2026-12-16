package db

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"

	"go.kenn.io/kata/internal/uid"
)

// ClaimNextMetadataPrefix identifies project-lifetime claim receipts.
const ClaimNextMetadataPrefix = "claim_next."

// ErrClaimNextUnsupported indicates that readiness cannot be decided locally.
var ErrClaimNextUnsupported = errors.New("claim-next requires visibility into all active projects and a non-federated target")

// ClaimNextReceiptKey scopes a hashed key to the immutable project identity.
func ClaimNextReceiptKey(projectUID, key string) string {
	return fmt.Sprintf("%s%s.%x", ClaimNextMetadataPrefix, projectUID, sha256.Sum256([]byte(key)))
}

type claimNextReceipt struct {
	Fingerprint string  `json:"fingerprint"`
	IssueUID    *string `json:"issue_uid"`
}

func decodeClaimNextReceipt(value string) (claimNextReceipt, error) {
	var receipt claimNextReceipt
	if err := json.Unmarshal([]byte(value), &receipt, json.RejectUnknownMembers(true)); err != nil {
		return claimNextReceipt{}, err
	}
	if !ValidReplayContentHash(receipt.Fingerprint) {
		return claimNextReceipt{}, errors.New("invalid claim-next receipt fingerprint")
	}
	if receipt.IssueUID == nil || (*receipt.IssueUID != "" && !uid.Valid(*receipt.IssueUID)) {
		return claimNextReceipt{}, errors.New("invalid claim-next receipt issue_uid")
	}
	return receipt, nil
}

// ClaimNextReadyTx keeps the readiness decision, assignment and receipt in the
// same writer transaction. A replay returns only the recorded UID so the caller
// can recheck the issue's current project and visibility before hydration.
func ClaimNextReadyTx(ctx context.Context, tx *sql.Tx, p ClaimNextReadyParams,
	ready func(context.Context, SpokeNameReader, int64, int, ReadyIssuesFilter) ([]Issue, error),
	claim func(context.Context, *sql.Tx, ClaimOwnerParams) (ClaimResult, error),
) (ClaimNextResult, error) {
	var result ClaimNextResult
	if err := ValidateTimedClaimTTL(p.TTL); err != nil {
		return result, err
	}
	var uid string
	var federated bool
	err := tx.QueryRowContext(ctx, `SELECT p.uid, EXISTS (
		SELECT 1 FROM federation_bindings b WHERE b.project_id=p.id
	) FROM projects p WHERE p.id=$1 AND p.deleted_at IS NULL`, p.ProjectID).Scan(&uid, &federated)
	if errors.Is(err, sql.ErrNoRows) {
		return result, ErrNotFound
	}
	if err != nil {
		return result, err
	}
	allowed, scoped := AuthorizedProjects(ctx)
	if scoped && !slices.Contains(allowed, uid) {
		return result, ErrNotFound
	}
	var key string
	if p.IdempotencyKey != "" {
		key = ClaimNextReceiptKey(uid, p.IdempotencyKey)
		var value string
		err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, key).Scan(&value)
		if err == nil {
			previous, err := decodeClaimNextReceipt(value)
			if err != nil {
				return result, err
			}
			if previous.Fingerprint != p.Fingerprint {
				return ClaimNextResult{Mismatch: true}, nil
			}
			return ClaimNextResult{Reused: true, ReplayUID: *previous.IssueUID}, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return result, err
		}
	}
	if scoped {
		// Ready queries hide links outside the admitted set. An unseen active
		// project may contain a blocker. The system project holds only events.
		args := []any{SystemProjectUID}
		visible := AuthorizedProjectPredicate(ctx, "uid", func(value any) string {
			args = append(args, value)
			return fmt.Sprintf("$%d", len(args))
		})
		query := `SELECT EXISTS (
			SELECT 1 FROM projects WHERE deleted_at IS NULL AND uid<>$1 AND NOT (` + visible + `)
		)`
		var hidden bool
		if err := tx.QueryRowContext(ctx, query, args...).Scan(&hidden); err != nil {
			return result, err
		}
		if hidden {
			return result, ErrClaimNextUnsupported
		}
	}
	if federated {
		return result, ErrClaimNextUnsupported
	}
	p.Now = ClaimNow(p.Now)
	issues, err := ready(ctx, tx, p.ProjectID, 1, ReadyIssuesFilter{At: p.Now, PriorityFirst: true, Unowned: true,
		Labels: p.Labels, ExcludeLabels: p.ExcludeLabels, DefaultTimezone: p.DefaultTimezone})
	if err != nil {
		return result, err
	}
	var issueUID string
	if len(issues) > 0 {
		claimed, err := claim(ctx, tx, ClaimOwnerParams{IssueID: issues[0].ID, Actor: p.Actor, TTL: p.TTL, Now: p.Now, IfUnowned: true})
		if err != nil {
			return result, err
		}
		result.Issue, result.Events = &claimed.Issue, claimed.Events
		issueUID = claimed.Issue.UID
	}
	if key != "" {
		value, err := json.Marshal(claimNextReceipt{Fingerprint: p.Fingerprint, IssueUID: &issueUID})
		if err != nil {
			return ClaimNextResult{}, err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES($1,$2)`, key, string(value)); err != nil {
			return ClaimNextResult{}, err
		}
	}
	return result, nil
}
