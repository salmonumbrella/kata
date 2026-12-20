package db

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// IssuePublicationSQL implements issue publication once for both SQL backends.
// Each store supplies its transaction, locking, and row-scanning primitives.
type IssuePublicationSQL struct {
	// Postgres row-locks the project in guards that run inside other writers.
	// SQLite's single writer already serializes them.
	Postgres bool
	// Transact runs a retried write transaction holding the project's lock.
	Transact func(ctx context.Context, projectID int64, run func(*sql.Tx) error) error
	// Time encodes a timestamp the way the backend stores sync claim times.
	Time func(time.Time) any
	// Binding returns one issue sync binding or ErrNotFound.
	Binding func(ctx context.Context, tx Transaction, bindingID int64) (IssueSyncBinding, error)
	// Issue returns a live issue in a live project.
	Issue           func(ctx context.Context, tx *sql.Tx, projectID, issueID int64) (Issue, error)
	RejectSpoke     func(ctx context.Context, tx *sql.Tx, projectID int64) error
	MappingByID     func(ctx context.Context, tx *sql.Tx, id int64) (ImportMapping, error)
	MappingBySource func(ctx context.Context, tx *sql.Tx, projectID int64, source, externalID string) (ImportMapping, error)
	AdoptMapping    func(ctx context.Context, tx *sql.Tx, projectID int64, source, externalID string, legacy []string) (ImportMapping, bool, error)
	// InsertEvent appends a local-only audit event for the guarded issue.
	InsertEvent func(ctx context.Context, tx *sql.Tx, guard IssuePublicationGuard, eventType, actor, payload string) (Event, error)
}

func (a IssuePublicationSQL) pending(ctx context.Context, tx Transaction, projectUID string) (*IssuePublication, error) {
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, IssuePublicationMetaPrefix+projectUID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return a.decodePending(ctx, tx, raw)
}

func decodeIssuePublication(raw string) (*IssuePublication, error) {
	var p IssuePublication
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return nil, fmt.Errorf("%w: invalid publication recovery state", ErrImportValidation)
	}
	return &p, nil
}

// decodePending recovers mirror purpose if an older daemon rewrote the v1
// journal without fields it did not understand. The matching durable queue
// supplies the purpose; claim and attachment still verify original ownership.
func (a IssuePublicationSQL) decodePending(ctx context.Context, tx Transaction, raw string) (*IssuePublication, error) {
	p, err := decodeIssuePublication(raw)
	if err != nil || p.MirrorOriginKey != "" || p.MirrorQueueKey != "" {
		return p, err
	}
	key := IssueMirrorMetaKey(p.ProjectUID, p.IssueUID, p.SourceKey)
	var work string
	err = tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, key).Scan(&work)
	if errors.Is(err, sql.ErrNoRows) {
		return p, nil
	}
	if err != nil {
		return nil, err
	}
	var m IssueMirror
	if err := json.Unmarshal([]byte(work), &m); err != nil {
		return nil, fmt.Errorf("%w: invalid issue mirror", ErrImportValidation)
	}
	if m.ProjectUID != p.ProjectUID || m.IssueUID != p.IssueUID || m.DestinationKey != p.SourceKey || m.SourceKey == "" || m.SourceKey == p.SourceKey {
		return nil, fmt.Errorf("%w: invalid issue mirror identity", ErrImportValidation)
	}
	p.MirrorOriginKey, p.MirrorQueueKey = m.SourceKey, key
	return p, nil
}

// Pending returns the project's unfinished publication, if any. lock makes
// PostgreSQL wait for a concurrent publication step on the same project.
func (a IssuePublicationSQL) Pending(ctx context.Context, tx Transaction, projectID int64, lock bool) (*IssuePublication, error) {
	query := `SELECT uid FROM projects WHERE id=$1`
	if lock && a.Postgres {
		query += ` FOR UPDATE`
	}
	var projectUID string
	err := tx.QueryRowContext(ctx, query, projectID).Scan(&projectUID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return a.pending(ctx, tx, projectUID)
}

// Save rewrites an existing recovery record.
func (a IssuePublicationSQL) Save(ctx context.Context, tx Transaction, p *IssuePublication) error {
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE meta SET value=$1 WHERE key=$2`, string(raw), IssuePublicationMetaPrefix+p.ProjectUID)
	return err
}

func (a IssuePublicationSQL) clear(ctx context.Context, tx Transaction, projectUID string) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key=$1`, IssuePublicationMetaPrefix+projectUID)
	return err
}

func (a IssuePublicationSQL) pendingError(ctx context.Context, tx Transaction, p *IssuePublication) error {
	issueRef := p.IssueUID
	var projectName, shortID string
	err := tx.QueryRowContext(ctx, `SELECT pr.name, i.short_id FROM projects pr JOIN issues i ON i.project_id=pr.id WHERE pr.uid=$1 AND i.uid=$2`, p.ProjectUID, p.IssueUID).Scan(&projectName, &shortID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if projectName != "" && shortID != "" {
		issueRef = projectName + "#" + shortID
	}
	return &IssuePublicationPendingError{AttemptUID: p.AttemptUID, Provider: p.Provider, SourceKey: p.SourceKey, IssueUID: p.IssueUID, IssueRef: issueRef, Phase: p.Phase}
}

// PendingIssuePublication reads the project's recovery record.
func (a IssuePublicationSQL) PendingIssuePublication(ctx context.Context, query Transaction, projectID int64) (*IssuePublication, error) {
	var raw string
	err := query.QueryRowContext(ctx, `SELECT m.value FROM projects p JOIN meta m ON m.key = CAST($1 AS TEXT) || p.uid WHERE p.id=$2`, IssuePublicationMetaPrefix, projectID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return a.decodePending(ctx, query, raw)
}

// owner returns the issue's mapping in source, and rejects an issue owned by
// an external root or another source.
func (a IssuePublicationSQL) owner(ctx context.Context, tx *sql.Tx, projectID, issueID int64, source, origin string) (*ImportMapping, error) {
	if origin != "" {
		return a.mirrorOwner(ctx, tx, projectID, issueID, source, origin)
	}
	if err := rejectPublicationRoot(ctx, tx, issueID); err != nil {
		return nil, err
	}
	var id sql.NullInt64
	var count, linked int
	if err := tx.QueryRowContext(ctx, `SELECT MIN(id), COUNT(*), COUNT(CASE WHEN source=$3 AND status_only=TRUE THEN 1 END) FROM import_mappings WHERE project_id=$1 AND issue_id=$2 AND object_type='issue' AND (source=$3 OR status_only=FALSE)`, projectID, issueID, source).Scan(&id, &count, &linked); err != nil {
		return nil, err
	}
	if count == 0 {
		return nil, nil
	}
	if linked > 0 {
		return nil, fmt.Errorf("%w: issue already linked in this source", ErrImportValidation)
	}
	m, err := a.MappingByID(ctx, tx, id.Int64)
	if err != nil {
		return nil, err
	}
	if count > 1 || m.Source != source {
		return nil, fmt.Errorf("%w: issue already has another source owner", ErrImportValidation)
	}
	return &m, nil
}

// mirrorOwner permits exactly one original owner and detects an existing destination.
func (a IssuePublicationSQL) mirrorOwner(ctx context.Context, tx *sql.Tx, projectID, issueID int64, source, origin string) (*ImportMapping, error) {
	if origin == "" || origin == source {
		return nil, ErrImportValidation
	}
	if err := rejectPublicationRoot(ctx, tx, issueID); err != nil {
		return nil, err
	}
	var original, others int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(CASE WHEN source=$3 AND status_only=FALSE THEN 1 END), COUNT(CASE WHEN source<>$3 AND status_only=FALSE THEN 1 END) FROM import_mappings WHERE project_id=$1 AND issue_id=$2 AND object_type='issue'`, projectID, issueID, origin).Scan(&original, &others); err != nil {
		return nil, err
	}
	if original != 1 || others != 0 {
		return nil, fmt.Errorf("%w: mirror origin is not the issue owner", ErrImportValidation)
	}
	var id sql.NullInt64
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT MIN(id), COUNT(*) FROM import_mappings WHERE project_id=$1 AND issue_id=$2 AND object_type='issue' AND source=$3 AND status_only=TRUE`, projectID, issueID, source).Scan(&id, &count); err != nil {
		return nil, err
	}
	if count > 1 {
		return nil, ErrImportValidation
	}
	if count == 0 {
		return nil, nil
	}
	m, err := a.MappingByID(ctx, tx, id.Int64)
	return &m, err
}

// remoteAliasesConflict allows an existing same-issue alias only when a
// publication is adopting that mapping, never when creating a status link.
func (a IssuePublicationSQL) remoteAliasesConflict(ctx context.Context, tx *sql.Tx, projectID int64, source, externalID string, aliases []string, adoptIssue *int64) (bool, error) {
	for _, alias := range aliases {
		if alias == "" || alias == externalID {
			continue
		}
		mapping, err := a.MappingBySource(ctx, tx, projectID, source, alias)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return false, err
		}
		if adoptIssue == nil || mapping.IssueID == nil || *mapping.IssueID != *adoptIssue {
			return true, nil
		}
	}
	return false, nil
}

func (a IssuePublicationSQL) claimHeld(ctx context.Context, tx *sql.Tx, g IssuePublicationGuard) error {
	var held int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM issue_sync_status WHERE binding_id=$1 AND sync_started_at=$2`, g.BindingID, a.Time(g.StartedAt)).Scan(&held); err != nil {
		return err
	}
	if held != 1 {
		return ErrIssueSyncAlreadyRunning
	}
	return nil
}

// claimedBinding returns the binding only while it is the version the guard
// claimed and the guard still holds its sync claim.
func (a IssuePublicationSQL) claimedBinding(ctx context.Context, tx *sql.Tx, g IssuePublicationGuard) (IssueSyncBinding, error) {
	b, err := a.Binding(ctx, tx, g.BindingID)
	if err != nil {
		return b, err
	}
	if b.ProjectID != g.ProjectID || !b.UpdatedAt.Equal(g.BindingUpdatedAt) {
		return b, ErrIssueSyncBindingChanged
	}
	return b, a.claimHeld(ctx, tx, g)
}

func (a IssuePublicationSQL) guardedIssue(ctx context.Context, tx *sql.Tx, g IssuePublicationGuard) (Issue, error) {
	issue, err := a.Issue(ctx, tx, g.ProjectID, g.IssueID)
	if err != nil {
		return issue, err
	}
	if issue.UID != g.IssueUID || issue.ProjectUID != g.ProjectUID {
		return issue, fmt.Errorf("%w: publication issue changed", ErrImportValidation)
	}
	return issue, nil
}

// validateMirrorBindings checks the live source and destination in the same
// transaction that admits a mirror attempt. Recovery deliberately bypasses it.
func (a IssuePublicationSQL) validateMirrorBindings(ctx context.Context, tx *sql.Tx, projectID int64, destination *IssueSyncBinding, origin string) error {
	var id int64
	err := tx.QueryRowContext(ctx, `SELECT id FROM issue_sync_bindings WHERE project_id=$1 AND source_key=$2`, projectID, origin).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrIssueSyncNotEnabled
	}
	if err != nil {
		return err
	}
	source, err := a.Binding(ctx, tx, id)
	if err != nil {
		return err
	}
	bindings := []IssueSyncBinding{source}
	if destination != nil {
		bindings = append(bindings, *destination)
	}
	for _, b := range bindings {
		if !b.Enabled {
			return ErrIssueSyncNotEnabled
		}
		mode, err := IssueStatusMode(b.Config)
		if err != nil {
			return err
		}
		if mode != "two-way" {
			return fmt.Errorf("%w: status mirrors require two-way sync", ErrImportValidation)
		}
	}
	return nil
}

// ClaimIssuePublication takes the binding's sync claim for one issue, or
// reports the mapping of an issue that is already published.
func (a IssuePublicationSQL) ClaimIssuePublication(ctx context.Context, in IssuePublicationClaimParams) (IssuePublicationClaim, error) {
	var out IssuePublicationClaim
	err := a.Transact(ctx, in.ProjectID, func(tx *sql.Tx) error {
		out = IssuePublicationClaim{}
		// An empty key is supported for direct publisher and recovery callers;
		// refuse ambiguity before acquiring a lease.
		var bindingID sql.NullInt64
		var matches int
		err := tx.QueryRowContext(ctx, `SELECT MIN(id), COUNT(*) FROM issue_sync_bindings
 WHERE project_id=$1 AND provider=$2 AND ($3='' OR source_key=$3)`, in.ProjectID, in.Provider, in.SourceKey).Scan(&bindingID, &matches)
		if err != nil {
			return err
		}
		if matches == 0 {
			return ErrNotFound
		}
		if matches > 1 {
			return ErrIssueSyncProjectAlreadyBound
		}
		b, err := a.Binding(ctx, tx, bindingID.Int64)
		if err != nil {
			return err
		}
		issue, err := a.Issue(ctx, tx, in.ProjectID, in.IssueID)
		if err != nil {
			return err
		}
		if err := a.RejectSpoke(ctx, tx, in.ProjectID); err != nil {
			return err
		}
		pending, err := a.pending(ctx, tx, issue.ProjectUID)
		if err != nil {
			return err
		}
		origin, queue := in.MirrorOriginKey, in.MirrorQueueKey
		if pending != nil && pending.IssueUID == issue.UID && pending.BindingID == b.ID {
			origin, queue = pending.MirrorOriginKey, pending.MirrorQueueKey
		}
		if origin != "" && queue != IssueMirrorMetaKey(issue.ProjectUID, issue.UID, b.SourceKey) {
			return fmt.Errorf("%w: invalid mirror queue key", ErrImportValidation)
		}
		owned, err := a.owner(ctx, tx, in.ProjectID, in.IssueID, b.SourceKey, origin)
		if err != nil {
			return err
		}
		if owned != nil {
			out = IssuePublicationClaim{Binding: b, Issue: issue, Mapping: owned}
			return nil
		}
		if pending != nil && (pending.IssueUID != issue.UID || pending.BindingID != b.ID) {
			return a.pendingError(ctx, tx, pending)
		}
		recovery := in.Recovery || pending != nil
		if !recovery && origin != "" {
			if issue.Status != "open" {
				out = IssuePublicationClaim{Binding: b, Issue: issue, MirrorSkippedClosed: true}
				return nil
			}
			if err := a.validateMirrorBindings(ctx, tx, in.ProjectID, &b, origin); err != nil {
				return err
			}
		}
		if !recovery && !b.Enabled {
			return ErrIssueSyncNotEnabled
		}
		if !recovery && issue.Status != "open" {
			return fmt.Errorf("%w: only open issues can be published", ErrImportValidation)
		}
		res, err := tx.ExecContext(ctx, `UPDATE issue_sync_status SET sync_started_at=$1, last_attempt_at=CASE WHEN $4 THEN last_attempt_at ELSE $1 END WHERE binding_id=$2 AND (sync_started_at IS NULL OR sync_started_at<$3)`, a.Time(in.Now), b.ID, a.Time(in.StaleBefore), origin != "")
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrIssueSyncAlreadyRunning
		}
		out = IssuePublicationClaim{Binding: b, Issue: issue, Pending: pending, Guard: IssuePublicationGuard{
			ProjectID: in.ProjectID, ProjectUID: issue.ProjectUID, IssueID: in.IssueID, IssueUID: issue.UID,
			BindingID: b.ID, BindingUpdatedAt: b.UpdatedAt, StartedAt: in.Now,
			ContentRevision: issue.ContentRevision, Recovery: recovery, MirrorOriginKey: origin, MirrorQueueKey: queue,
		}}
		return nil
	})
	return out, err
}

// BeginIssuePublication records the attempt before its single remote create.
func (a IssuePublicationSQL) BeginIssuePublication(ctx context.Context, g IssuePublicationGuard, attemptUID string) (IssuePublication, error) {
	var out IssuePublication
	if g.Recovery || attemptUID == "" {
		return out, fmt.Errorf("%w: invalid publication attempt", ErrImportValidation)
	}
	err := a.Transact(ctx, g.ProjectID, func(tx *sql.Tx) error {
		b, err := a.claimedBinding(ctx, tx, g)
		if err != nil {
			return err
		}
		if g.MirrorOriginKey == "" && !b.Enabled {
			return ErrIssueSyncNotEnabled
		}
		if g.MirrorOriginKey != "" {
			if err := a.validateMirrorBindings(ctx, tx, g.ProjectID, nil, g.MirrorOriginKey); err != nil {
				return err
			}
		}
		old, err := a.pending(ctx, tx, g.ProjectUID)
		if err != nil {
			return err
		}
		if old != nil {
			return a.pendingError(ctx, tx, old)
		}
		issue, err := a.guardedIssue(ctx, tx, g)
		if err != nil {
			return err
		}
		if issue.ContentRevision != g.ContentRevision || issue.Status != "open" {
			return fmt.Errorf("%w: publication issue changed", ErrImportValidation)
		}
		owned, err := a.owner(ctx, tx, g.ProjectID, g.IssueID, b.SourceKey, g.MirrorOriginKey)
		if err != nil {
			return err
		}
		if owned != nil {
			return fmt.Errorf("%w: issue already published", ErrImportValidation)
		}
		out = IssuePublication{
			AttemptUID: attemptUID, ProjectUID: g.ProjectUID, IssueUID: g.IssueUID, BindingID: b.ID,
			Provider: b.Provider, SourceKey: b.SourceKey, ContentRevision: g.ContentRevision,
			Phase: IssuePublicationDispatching, MirrorOriginKey: g.MirrorOriginKey, MirrorQueueKey: g.MirrorQueueKey,
		}
		raw, err := json.Marshal(out)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES($1,$2)`, IssuePublicationMetaPrefix+g.ProjectUID, string(raw))
		return err
	})
	return out, err
}

// RecordIssuePublicationCreated keeps a confirmed remote identity for
// attachment or recovery. It needs no live claim: the identity stays true
// even if the binding changed during the remote request.
func (a IssuePublicationSQL) RecordIssuePublicationCreated(ctx context.Context, g IssuePublicationGuard, attemptUID string, remote IssuePublicationRemote) error {
	return a.Transact(ctx, g.ProjectID, func(tx *sql.Tx) error {
		p, err := a.pending(ctx, tx, g.ProjectUID)
		if err != nil {
			return err
		}
		if p == nil || p.AttemptUID != attemptUID || p.IssueUID != g.IssueUID || p.BindingID != g.BindingID ||
			remote.ExternalID == "" || (p.Remote != nil && p.Remote.ExternalID != remote.ExternalID) {
			return fmt.Errorf("%w: publication identity does not match the pending attempt", ErrImportValidation)
		}
		p.Remote, p.Phase = &remote, IssuePublicationCreated
		return a.Save(ctx, tx, p)
	})
}

// AttachIssuePublication atomically links the verified remote object to the
// claimed issue, clears the attempt, and records the audit event.
func (a IssuePublicationSQL) AttachIssuePublication(ctx context.Context, in IssuePublicationAttach) (ImportMapping, []Event, error) {
	var mapping ImportMapping
	var events []Event
	g, remote := in.Guard, in.Remote
	err := a.Transact(ctx, g.ProjectID, func(tx *sql.Tx) error {
		events = nil
		b, err := a.claimedBinding(ctx, tx, g)
		if err != nil {
			return err
		}
		p, err := a.pending(ctx, tx, g.ProjectUID)
		if err != nil {
			return err
		}
		mismatch := strings.TrimSpace(in.Actor) == "" || remote.ExternalID == "" || (remote.Status != "open" && remote.Status != "closed")
		if p == nil {
			// Restore adoption has no attempt and must not race ordinary sync.
			mismatch = mismatch || in.AttemptUID != "" || b.Enabled
		} else {
			mismatch = mismatch || p.AttemptUID != in.AttemptUID || p.IssueUID != g.IssueUID || p.BindingID != b.ID || p.SourceKey != b.SourceKey ||
				(p.Remote != nil && p.Remote.ExternalID != remote.ExternalID)
		}
		if mismatch {
			return fmt.Errorf("%w: publication does not match the pending attempt", ErrImportValidation)
		}
		issue, err := a.guardedIssue(ctx, tx, g)
		if err != nil {
			return err
		}
		if err := a.RejectSpoke(ctx, tx, g.ProjectID); err != nil {
			return err
		}
		origin := ""
		if p != nil {
			origin = p.MirrorOriginKey
		}
		owned, err := a.owner(ctx, tx, g.ProjectID, g.IssueID, b.SourceKey, origin)
		if err != nil {
			return err
		}
		if owned != nil && owned.ExternalID != remote.ExternalID {
			return fmt.Errorf("%w: issue already published", ErrImportValidation)
		}
		conflict, err := a.remoteAliasesConflict(ctx, tx, g.ProjectID, b.SourceKey, remote.ExternalID, remote.LegacyExternalIDs, &g.IssueID)
		if err != nil {
			return err
		}
		if conflict {
			return fmt.Errorf("%w: remote object already maps to another issue", ErrImportValidation)
		}
		var found bool
		mapping, found, err = a.AdoptMapping(ctx, tx, g.ProjectID, b.SourceKey, remote.ExternalID, remote.LegacyExternalIDs)
		if err != nil {
			return err
		}
		if !found {
			if _, err = tx.ExecContext(ctx, `INSERT INTO import_mappings(source,external_id,object_type,project_id,issue_id,source_updated_at,status_only) VALUES($1,$2,'issue',$3,$4,$5,$6) ON CONFLICT(source,external_id,object_type,project_id) DO NOTHING`,
				b.SourceKey, remote.ExternalID, g.ProjectID, g.IssueID, publishedSourceVersion(p, issue, remote), p != nil && p.MirrorOriginKey != ""); err != nil {
				return err
			}
			if mapping, err = a.MappingBySource(ctx, tx, g.ProjectID, b.SourceKey, remote.ExternalID); err != nil {
				return err
			}
		}
		if mapping.IssueID == nil || *mapping.IssueID != g.IssueID {
			return fmt.Errorf("%w: remote object already maps to another issue", ErrImportValidation)
		}
		mode, err := IssueStatusMode(b.Config)
		if err != nil {
			return err
		}
		var observedAt, rawStatus, pendingEvent any
		if !remote.Version.IsZero() {
			observedAt, rawStatus = remote.Version.UTC().Format(time.RFC3339Nano), remote.RawStatus
		}
		if p != nil && mode == "two-way" && p.PendingEventUID != "" {
			pendingEvent = p.PendingEventUID
		}
		// An observation-only import keeps the native status while the provider
		// repeats a recorded observation. Recording a remote status that differs
		// from the native one would hide it from the first import, so leave it
		// unobserved. The exception is a native close made after publication
		// began: the remote is still open, and recording that keeps the first
		// import from reopening the issue.
		if remote.Status != issue.Status && pendingEvent == nil && ((p != nil && p.MirrorOriginKey != "") || (remote.ObservationOnly && (issue.Status != "closed" || remote.Status != "open"))) {
			observedAt, rawStatus = nil, nil
		}
		var effectiveStatus any
		if observedAt != nil {
			effectiveStatus = remote.Status
		}
		if _, err = tx.ExecContext(ctx, `UPDATE import_mappings SET observed_status=$1,observed_status_at=$2,remote_locator=NULLIF($3,''),pending_event_uid=$4,observed_effective_status=$6 WHERE id=$5`, rawStatus, observedAt, remote.Locator, pendingEvent, mapping.ID, effectiveStatus); err != nil {
			return err
		}
		if remote.ObservationOnly && !found && (p == nil || p.MirrorOriginKey == "") {
			published := issue.ContentRevision
			if p != nil {
				published = p.ContentRevision
			}
			config, err := WithIssueSyncPublishedRevision(b.Config, remote.ExternalID, published)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE issue_sync_bindings SET config_json=$1, updated_at=$2 WHERE id=$3`, string(config), a.Time(NextIssueSyncBindingUpdatedAt(b.UpdatedAt, time.Now())), b.ID); err != nil {
				return err
			}
		}
		if p != nil {
			if p.MirrorOriginKey != "" {
				if p.MirrorQueueKey != IssueMirrorMetaKey(g.ProjectUID, g.IssueUID, b.SourceKey) {
					return ErrImportValidation
				}
				if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key=$1`, p.MirrorQueueKey); err != nil {
					return err
				}
			}
			if err := a.clear(ctx, tx, g.ProjectUID); err != nil {
				return err
			}
		} else if found {
			// A repeated restore adoption already holds this link.
			return nil
		}
		payload, err := IssuePublishedPayload(in.AttemptUID, b.Provider, remote.ExternalID, remote.URL, p == nil)
		if err != nil {
			return err
		}
		event, err := a.InsertEvent(ctx, tx, g, IssuePublishedEventType, in.Actor, payload)
		if err != nil {
			return err
		}
		events = []Event{event}
		return nil
	})
	return mapping, events, err
}

// publishedSourceVersion is the source timestamp a new mapping starts from.
// When the native title or body changed after the attempt's snapshot was sent,
// it is dated just after the observed remote version, so the import keeps the
// native text until the provider changes the object again. Observation-only
// providers have no source clock; their first import compares the published
// content revision instead.
func publishedSourceVersion(p *IssuePublication, issue Issue, remote IssuePublicationRemote) any {
	if remote.ObservationOnly {
		return nil
	}
	version := remote.SourceUpdatedAt
	if p != nil && p.ContentRevision != issue.ContentRevision && !remote.Version.IsZero() {
		if version == nil {
			version = &remote.Version
		}
		version = new(version.Add(time.Millisecond))
	}
	if version == nil {
		return nil
	}
	return version.UTC().Format(time.RFC3339Nano)
}

// ResolveIssuePublication clears an attempt on an attributed attestation that
// it created no remote object, and records that as a local audit event.
func (a IssuePublicationSQL) ResolveIssuePublication(ctx context.Context, in IssuePublicationResolve) ([]Event, error) {
	if strings.TrimSpace(in.Message) == "" || strings.TrimSpace(in.Actor) == "" || in.AttemptUID == "" {
		return nil, fmt.Errorf("%w: resolution requires an attempt, actor, and message", ErrImportValidation)
	}
	g := in.Guard
	var events []Event
	err := a.Transact(ctx, g.ProjectID, func(tx *sql.Tx) error {
		events = nil
		if err := a.claimHeld(ctx, tx, g); err != nil {
			return err
		}
		p, err := a.pending(ctx, tx, g.ProjectUID)
		if err != nil {
			return err
		}
		if p == nil || p.AttemptUID != in.AttemptUID || p.IssueUID != g.IssueUID || p.BindingID != g.BindingID {
			return fmt.Errorf("%w: resolution does not match the pending attempt", ErrImportValidation)
		}
		payload, err := json.Marshal(struct {
			AttemptUID string `json:"attempt_uid"`
			Message    string `json:"message"`
			Provider   string `json:"provider"`
			Resolution string `json:"resolution"`
		}{in.AttemptUID, in.Message, p.Provider, "not_created"})
		if err != nil {
			return err
		}
		event, err := a.InsertEvent(ctx, tx, g, IssuePublicationResolvedEventType, in.Actor, string(payload))
		if err != nil {
			return err
		}
		events = []Event{event}
		return a.clear(ctx, tx, g.ProjectUID)
	})
	return events, err
}

// ReleaseIssuePublication returns the guard's sync claim.
func (a IssuePublicationSQL) ReleaseIssuePublication(ctx context.Context, g IssuePublicationGuard) error {
	return a.Transact(ctx, g.ProjectID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE issue_sync_status SET sync_started_at=NULL WHERE binding_id=$1 AND sync_started_at=$2`, g.BindingID, a.Time(g.StartedAt))
		return err
	})
}

// BindingConflict reports a pending attempt when the conflicting binding
// needs recovery. A zero binding ID means a provider-only retarget.
func (a IssuePublicationSQL) BindingConflict(ctx context.Context, tx Transaction, projectID int64, provider string, bindingID int64) error {
	p, err := a.Pending(ctx, tx, projectID, true)
	if err != nil {
		return err
	}
	if p != nil && p.Provider == provider && (bindingID == 0 || p.BindingID == bindingID) {
		return a.pendingError(ctx, tx, p)
	}
	return ErrIssueSyncProjectAlreadyBound
}

// EnsureNoPending rejects a change that would strand an unfinished
// publication. issueID zero protects the whole project; otherwise only the
// pending issue is protected and other issues stay writable.
func (a IssuePublicationSQL) EnsureNoPending(ctx context.Context, tx Transaction, projectID, issueID int64) error {
	p, err := a.Pending(ctx, tx, projectID, true)
	if err != nil || p == nil {
		return err
	}
	if issueID != 0 {
		var issueUID string
		err = tx.QueryRowContext(ctx, `SELECT uid FROM issues WHERE id=$1 AND project_id=$2`, issueID, projectID).Scan(&issueUID)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && issueUID != p.IssueUID) {
			return nil
		}
		if err != nil {
			return err
		}
	}
	return a.pendingError(ctx, tx, p)
}

// EnsureImportAllowed blocks content import from a source whose publication is
// unfinished: importing its remote object would create a second native issue.
func (a IssuePublicationSQL) EnsureImportAllowed(ctx context.Context, tx Transaction, projectUID, source string) error {
	p, err := a.pending(ctx, tx, projectUID)
	if err != nil || p == nil || p.SourceKey != source {
		return err
	}
	return fmt.Errorf("%w: unresolved publication %s blocks content import", ErrImportValidation, p.AttemptUID)
}

// EnsureMappingAllowed keeps a mapping write from claiming the pending issue
// or the remote identity its attempt already holds.
func (a IssuePublicationSQL) EnsureMappingAllowed(ctx context.Context, tx Transaction, params ImportMappingParams) error {
	if params.ObjectType != "issue" {
		return nil
	}
	p, err := a.Pending(ctx, tx, params.ProjectID, true)
	if err != nil || p == nil {
		return err
	}
	if params.IssueID != nil {
		if err := a.EnsureNoPending(ctx, tx, params.ProjectID, *params.IssueID); err != nil {
			return err
		}
	}
	if p.SourceKey == params.Source && p.Remote != nil && p.Remote.ExternalID == params.ExternalID {
		return a.pendingError(ctx, tx, p)
	}
	return nil
}

// EnsureReplayAllowed keeps a full restore, which already holds the backend's
// exclusive restore lock, from replacing live identities under an attempt.
func (a IssuePublicationSQL) EnsureReplayAllowed(ctx context.Context, tx Transaction) error {
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE substr(key,1,length($1))=$1 ORDER BY key LIMIT 1`, IssuePublicationMetaPrefix).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	p, err := decodeIssuePublication(raw)
	if err != nil {
		return err
	}
	return a.pendingError(ctx, tx, p)
}

// EnsureProjection keeps a federation rebuild from deleting the pending issue.
// A scoped rebuild checks it only when the scope includes it.
func (a IssuePublicationSQL) EnsureProjection(ctx context.Context, tx Transaction, projectID int64, projection FoldProjection, scope []string) error {
	p, err := a.Pending(ctx, tx, projectID, false)
	if err != nil || p == nil || (len(scope) > 0 && !slices.Contains(scope, p.IssueUID)) {
		return err
	}
	if issue, ok := projection.Issues[p.IssueUID]; ok && issue.DeletedAt == nil {
		return nil
	}
	return a.pendingError(ctx, tx, p)
}

// PendingTwoWay returns an attempt only if its own binding accepts outbound changes.
func (a IssuePublicationSQL) PendingTwoWay(ctx context.Context, tx Transaction, projectID int64) (*IssuePublication, error) {
	p, err := a.Pending(ctx, tx, projectID, false)
	if err != nil || p == nil {
		return nil, err
	}
	b, err := a.Binding(ctx, tx, p.BindingID)
	if err != nil {
		return nil, err
	}
	mode, err := IssueStatusMode(b.Config)
	if err != nil || mode != "two-way" {
		return nil, err
	}
	return p, nil
}

// RecordStatusIntent keeps a two-way status change made to the pending issue.
// It has no mapping yet, so the attempt carries the intent until attachment.
func (a IssuePublicationSQL) RecordStatusIntent(ctx context.Context, tx Transaction, event Event) error {
	p, err := a.pending(ctx, tx, event.ProjectUID)
	if err != nil || p == nil || event.IssueUID == nil || p.IssueUID != *event.IssueUID {
		return err
	}
	b, err := a.Binding(ctx, tx, p.BindingID)
	if err != nil {
		return err
	}
	mode, err := IssueStatusMode(b.Config)
	if err != nil || mode != "two-way" {
		return err
	}
	if _, ok := IssueStatusEventDesiredForSource(event.Type, []byte(event.Payload), p.SourceKey); !ok {
		return nil
	}
	p.PendingEventUID = event.UID
	return a.Save(ctx, tx, p)
}

// ClearStatusIntent revokes the attempt's status intent when its binding
// changes to one-way, as the same update does for existing mappings.
func (a IssuePublicationSQL) ClearStatusIntent(ctx context.Context, tx Transaction, binding IssueSyncBinding) error {
	p, err := a.Pending(ctx, tx, binding.ProjectID, false)
	if err != nil || p == nil || p.SourceKey != binding.SourceKey || p.PendingEventUID == "" {
		return err
	}
	p.PendingEventUID = ""
	return a.Save(ctx, tx, p)
}

// EnsureMoveAllowed keeps a move from carrying the issue's mappings onto an
// identity the target project has reserved for recovery, or away from a
// source binding that still holds its published content revision.
func (a IssuePublicationSQL) EnsureMoveAllowed(ctx context.Context, tx *sql.Tx, issueID, sourceProjectID, targetProjectID int64) error {
	rows, err := tx.QueryContext(ctx, `SELECT m.source, m.external_id, b.config_json FROM import_mappings m
 LEFT JOIN issue_sync_bindings b ON b.project_id=m.project_id AND b.source_key=m.source
 WHERE m.issue_id=$1 AND m.project_id=$2 AND m.object_type='issue'`, issueID, sourceProjectID)
	if err != nil {
		return err
	}
	var mappings []ImportMappingParams
	for rows.Next() {
		m := ImportMappingParams{ProjectID: targetProjectID, ObjectType: "issue", IssueID: &issueID}
		var config []byte
		if err := rows.Scan(&m.Source, &m.ExternalID, &config); err != nil {
			return errors.Join(err, rows.Close())
		}
		if config != nil {
			unimported, err := HasIssueSyncPublishedRevision(config, m.ExternalID)
			if err != nil {
				return errors.Join(err, rows.Close())
			}
			if unimported {
				return errors.Join(fmt.Errorf("%w: a published issue must complete its first import before it can move", ErrImportValidation), rows.Close())
			}
		}
		mappings = append(mappings, m)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, m := range mappings {
		if err := a.EnsureMappingAllowed(ctx, tx, m); err != nil {
			return err
		}
	}
	return nil
}

func rejectPublicationRoot(ctx context.Context, tx *sql.Tx, issueID int64) error {
	var roots int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM external_root_bindings WHERE issue_id=$1 AND active=1`, issueID).Scan(&roots); err != nil {
		return err
	}
	if roots != 0 {
		return ErrExternalRootIssueSyncConflict
	}
	return nil
}
