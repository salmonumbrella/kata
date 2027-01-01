package issueapi

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
)

// Unsupported storage adapters fail closed. Both stock backends expose these
// operations. A receipt lookup alone cannot distinguish competing creations.
type keyedProofStore interface {
	BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error)
	BeginKeyedRead(context.Context) (*sql.Tx, error)
	KeyedCreateProjection(context.Context, *sql.Tx, int64, string) (db.Event, db.Issue, db.FederationBinding, error)
	KeyedCreateReceiptSet(context.Context, db.Transaction, int64, string, time.Time) (int64, string, error)
}

var (
	errUnproven       = errors.New("keyed-create admission is unproven")
	errKeyedHistory   = errors.New("project history excludes coordinated create")
	errKeyedUnsettled = errors.New("federation completion is unproven")
)

// Exclude reset boundaries and any snapshot or move history. This intentionally
// supports a smaller set of projects than ordinary federation.
func simpleHistory(ctx context.Context, tx db.Transaction, id int64, projectUID string) error {
	var clean, available bool
	err := tx.QueryRowContext(ctx, `SELECT
 NOT EXISTS (SELECT 1 FROM purge_log WHERE project_id=$1)
 AND NOT EXISTS (SELECT 1 FROM project_purge_log WHERE project_id=$1)
 AND NOT EXISTS (SELECT 1 FROM meta WHERE key=$2)
 AND NOT EXISTS (SELECT 1 FROM events WHERE project_id=$1 AND
 (type IN ('issue.moved','sync.reset_required') OR type IN (`+db.FederationSnapshotEventTypesSQL()+`))),
 NOT EXISTS (SELECT 1 FROM meta WHERE key=$3)
 AND NOT EXISTS (SELECT 1 FROM federation_quarantine WHERE project_id=$1)`, id, db.ProjectStreamResetMetadataPrefix+projectUID, db.FederationLeaveFencePrefix+projectUID).Scan(&clean, &available)
	if err != nil {
		return errUnproven
	}
	if !clean {
		return errKeyedHistory
	}
	if !available {
		return errUnproven
	}
	return nil
}

func rootFence(ctx context.Context, tx db.Transaction, a api.KeyedCreateAuthority) error {
	if err := db.CheckProjectAccessTransaction(ctx, tx, a.ProjectUID); err != nil {
		return err
	}
	return rootEvidence(ctx, tx, a)
}

// rootEvidence contains only reads. The caller owns the authorization mode.
func rootEvidence(ctx context.Context, tx db.Transaction, a api.KeyedCreateAuthority) error {
	var one int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM projects p
 JOIN federation_bindings b ON b.project_id=p.id
 JOIN federation_enrollments e ON e.project_id=p.id
 WHERE p.id=$1 AND p.uid=$2 AND p.deleted_at IS NULL
 AND b.role='hub' AND b.enabled=1 AND b.relay_config IS NULL
 AND b.hub_project_uid=p.uid AND b.replay_horizon_event_id=$3
 AND e.id=$4 AND e.spoke_instance_uid=$5 AND e.bound_actor=$6
 AND e.revoked_at IS NULL AND e.parent_token_id IS NULL
 AND (',' || e.capabilities || ',') LIKE '%,pull,%'
 AND (',' || e.capabilities || ',') LIKE '%,push,%'
 AND e.relay_binding_uid IS NULL AND e.relay_protocol_version=0
 AND e.relay_serve_downstream=0 AND e.allow_adoption_snapshot_authors=0
 AND e.adoption_baseline_open=0 AND e.adoption_baseline_next_source_event_id=0
 AND e.adoption_baseline_end_source_event_id=0
 AND EXISTS(SELECT 1 FROM meta WHERE key='instance_uid' AND value=$7)`, a.ProjectID, a.ProjectUID, a.Horizon, a.EnrollmentID, a.SpokeUID, a.Actor, a.RootUID).Scan(&one)
	if err != nil {
		return errUnproven
	}
	return simpleHistory(ctx, tx, a.ProjectID, a.ProjectUID)
}

func rootReadProof(ctx context.Context, store db.Storage, a api.KeyedCreateAuthority) error {
	s, ok := store.(keyedProofStore)
	if !ok || !db.ProjectAttributionVisible(ctx, a.ProjectUID) || httpd.AuthorizeProjectTarget(ctx, a.ProjectUID) != nil {
		return errUnproven
	}
	// Keep the authorized query scope. Native project transaction checks take
	// write locks and belong exclusively to the POST path.
	tx, err := s.BeginKeyedRead(ctx)
	if err != nil {
		return errUnproven
	}
	evidence := rootEvidence(ctx, tx, a)
	if err := tx.Rollback(); err != nil || evidence != nil {
		return errUnproven
	}
	allowed, err := store.ProjectAccessibleToActor(ctx, a.Actor, a.ProjectUID)
	if err != nil || !allowed || !keyedProjectCurrent(ctx, store, a.ProjectID, a.ProjectUID) {
		return errUnproven
	}
	return nil
}

// This runs inside the ordinary project's idempotency lock, including on reuse.
// A writable transaction is necessary because BeginTx skips admission fences
// for read-only transactions. The only operations here are checks, then rollback.
func rootLockedProof(ctx context.Context, store db.Storage, a api.KeyedCreateAuthority, key string, since time.Time) (string, error) {
	s, ok := store.(keyedProofStore)
	if !ok {
		return "", errUnproven
	}
	tx, err := s.BeginTx(ctx, nil)
	if err != nil {
		return "", errUnproven
	}
	defer func() { _ = tx.Rollback() }()
	n, eventUID, err := s.KeyedCreateReceiptSet(ctx, tx, a.ProjectID, key, since)
	if err != nil || n < 0 || n > 1 || (n == 0) != (eventUID == "") || (a.PriorEventUID != "" && (n != 1 || eventUID != a.PriorEventUID)) {
		return "", errUnproven
	}
	if n == 1 {
		var hash string
		err = tx.QueryRowContext(ctx, `SELECT e.content_hash FROM events e JOIN issues i ON i.uid=e.issue_uid
 WHERE e.project_id=$1 AND i.project_id=$1 AND e.uid=$2 AND e.origin_instance_uid=$3
 AND e.type='issue.created' AND e.id >= $4`, a.ProjectID, eventUID, a.RootUID, a.Horizon).Scan(&hash)
		if err != nil || !db.ValidReplayContentHash(hash) || (a.PriorEventUID != "" && hash != a.PriorHash) {
			return "", errUnproven
		}
	}
	return eventUID, nil
}

func completedAttempt(start, success *time.Time) bool {
	return start != nil && success != nil && !start.IsZero() && !success.IsZero() && !success.Before(*start)
}

// Push starts can share a stored millisecond with an earlier success.
func completedPush(start, success *time.Time) bool {
	return completedAttempt(start, success) && success.After(*start)
}

// The preflight never advances a cursor, acknowledges work or starts sync.
func spokeProof(ctx context.Context, store db.Storage, b db.FederationBinding, key, rootUID string, since time.Time) (string, error) {
	s, ok := store.(keyedProofStore)
	if !ok || !b.IsDirectSpoke() || !b.Enabled || !b.PushEnabled || b.ReplayHorizonEventID <= 0 {
		return "", errUnproven
	}
	local := store.InstanceUID()
	maxLocal, err := store.MaxLocalOriginEventID(ctx, b.ProjectID)
	if err != nil {
		return "", errUnproven
	}
	if maxLocal != 0 {
		return "", errKeyedHistory
	}
	if b.PushCursorEventID != 0 {
		return "", errUnproven
	}
	status, statusErr := store.FederationSyncStatusByProject(ctx, b.ProjectID)
	if statusErr == nil && status.ProjectID == b.ProjectID && status.LastResetAt != nil {
		return "", errKeyedHistory
	}
	unsettled := statusErr != nil || status.ProjectID != b.ProjectID || b.PullCursorEventID < b.ReplayHorizonEventID || status.LastError != nil || status.LastErrorAt != nil || !completedAttempt(status.LastPullStartedAt, status.LastPullSuccessAt) || !completedPush(status.LastPushStartedAt, status.LastPushSuccessAt)
	count, high, err := store.PendingFederationPushStats(ctx, b.ProjectID, local, 0)
	if err != nil {
		return "", errUnproven
	}
	unsettled = unsettled || count != 0 || high != 0
	kept, err := store.HasKeptFederationEvents(ctx, b.ProjectID)
	if err != nil || kept {
		return "", errUnproven
	}
	moved, err := store.LocallyMovedIssues(ctx, b.ProjectID)
	if err != nil || len(moved) != 0 {
		return "", errUnproven
	}
	// Both stock backends apply the original caller's fences on BeginTx.
	// Read evidence in the same transaction and roll it back without writes.
	tx, err := s.BeginTx(ctx, nil)
	if err != nil {
		return "", errUnproven
	}
	defer func() { _ = tx.Rollback() }()
	if err := db.CheckProjectAccessTransaction(ctx, tx, b.HubProjectUID); err != nil {
		return "", errUnproven
	}
	if err := db.CheckFederationMoveSourceLifecycle(ctx, tx, b.ProjectID, local, false); err != nil {
		return "", errUnproven
	}
	if err := simpleHistory(ctx, tx, b.ProjectID, b.HubProjectUID); err != nil {
		return "", err
	}
	if unsettled {
		return "", errKeyedUnsettled
	}
	var one int
	insecure := 0
	if b.AllowInsecure {
		insecure = 1
	}
	err = tx.QueryRowContext(ctx, `SELECT 1 FROM projects p JOIN federation_bindings b ON b.project_id=p.id
 JOIN federation_sync_status s ON s.project_id=p.id
 WHERE p.id=$1 AND p.uid=$2 AND p.deleted_at IS NULL AND b.hub_project_uid=p.uid
 AND b.role='spoke' AND b.enabled=1 AND b.push_enabled=1 AND b.relay_config IS NULL
 AND b.hub_url=$3 AND b.hub_project_id=$4 AND b.bound_actor=$5 AND b.allow_insecure=$6
 AND b.replay_horizon_event_id=$7 AND b.pull_cursor_event_id >= $7 AND b.push_cursor_event_id=0
 AND s.last_pull_started_at IS NOT NULL AND s.last_pull_success_at >= s.last_pull_started_at
 AND s.last_push_started_at IS NOT NULL AND s.last_push_success_at > s.last_push_started_at
 AND s.last_error IS NULL AND s.last_error_at IS NULL AND s.last_reset_at IS NULL
 AND EXISTS(SELECT 1 FROM meta WHERE key='instance_uid' AND value=$8)
 AND NOT EXISTS(SELECT 1 FROM events e WHERE e.project_id=p.id AND e.type IN (`+db.FederationPushEventTypesSQL()+`) AND (e.origin_instance_uid=$8 OR ($9<>'' AND e.origin_instance_uid<>$9)))`, b.ProjectID, b.HubProjectUID, b.HubURL, b.HubProjectID, b.Actor, insecure, b.ReplayHorizonEventID, local, rootUID).Scan(&one)
	if err != nil {
		return "", errUnproven
	}
	n, eventUID, err := s.KeyedCreateReceiptSet(ctx, tx, b.ProjectID, key, since)
	if err != nil || n > 1 || (n == 1 && eventUID == "") {
		return "", errUnproven
	}
	return eventUID, nil
}
