package issueapi

import (
	"context"
	"encoding/json/v2"
	"time"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
)

// keyedProjectCurrent preserves the original selection. Refresh a copy so the
// response middleware still performs its own release check against admission.
func keyedProjectCurrent(ctx context.Context, store db.Storage, id int64, projectUID string) bool {
	if ctx.Err() != nil || !db.ProjectAttributionVisible(ctx, projectUID) || httpd.AuthorizeProjectTarget(ctx, projectUID) != nil {
		return false
	}
	if decision, _ := ctx.Value(httpd.ProjectAccessContextKey{}).(*httpd.ProjectAccessDecision); decision != nil {
		check := *decision
		if check.RevalidateRelease(ctx) != nil {
			return false
		}
	}
	project, err := httpd.ActiveProjectByID(ctx, store, id)
	return err == nil && project.UID == projectUID && ctx.Err() == nil
}

// releaseKeyedReceipt is the common disclosure boundary for both outcomes.
func releaseKeyedReceipt(ctx context.Context, cfg httpd.Config, b db.FederationBinding, r api.FederatedCreateReceipt, out *api.MutationResponse) (*api.MutationResponse, error) {
	if ctx.Err() != nil || r.Reused == nil || r.Authority.ProjectUID != b.HubProjectUID || r.Authority.SpokeUID != cfg.DB.InstanceUID() || r.Authority.Actor != b.Actor || (cfg.HostAccess != nil && !httpd.HostAccessGoverns(ctx)) {
		return nil, unknownCreate()
	}
	current, err := cfg.DB.FederationBindingByProject(ctx, b.ProjectID)
	if err != nil || !sameKeyedBinding(b, current) || !keyedProjectCurrent(ctx, cfg.DB, b.ProjectID, b.HubProjectUID) || httpd.RequireHostAccessLease(ctx) != nil || ctx.Err() != nil {
		return nil, unknownCreate()
	}
	if out != nil {
		return out, nil
	}
	return nil, api.NewError(503, "hub_create_pending", "Root confirmed issue "+r.IssueUID+". Its local receipt is pending.", hubRetryHint, map[string]any{
		"sent": true, "pending": true, "issue_uid": r.IssueUID,
		"event_uid": r.EventUID, "project_uid": r.Authority.ProjectUID, "reused": *r.Reused,
	})
}

// observeKeyedReceipt never consults a pooled reader between cardinality and
// hydration. Release the snapshot before calling the HTTP projection helpers.
func observeKeyedReceipt(ctx context.Context, store db.Storage, b db.FederationBinding, d api.KeyedIssue, r api.FederatedCreateReceipt) (db.Event, db.Issue, error) {
	var emptyEvent db.Event
	var emptyIssue db.Issue
	s, ok := store.(keyedProofStore)
	if !ok || r.Reused == nil || r.Authority.Version != 1 || r.Authority.ProjectUID != b.HubProjectUID || r.Authority.SpokeUID != store.InstanceUID() || r.Authority.Actor != b.Actor || r.Authority.RootUID == r.Authority.SpokeUID || !db.ProjectAttributionVisible(ctx, b.HubProjectUID) || httpd.AuthorizeProjectTarget(ctx, b.HubProjectUID) != nil {
		return emptyEvent, emptyIssue, errUnproven
	}
	tx, err := s.BeginKeyedRead(ctx)
	if err != nil {
		return emptyEvent, emptyIssue, errUnproven
	}
	defer func() { _ = tx.Rollback() }()
	since := time.Now().Add(-idempotencyWindow)
	n, eventUID, err := s.KeyedCreateReceiptSet(ctx, tx, b.ProjectID, d.Key, since)
	if err != nil || n != 1 || eventUID != r.EventUID {
		return emptyEvent, emptyIssue, errUnproven
	}
	project, err := store.ProjectByUIDTx(ctx, tx, b.HubProjectUID)
	if err != nil || project.ID != b.ProjectID || project.UID != r.Authority.ProjectUID || project.DeletedAt != nil {
		return emptyEvent, emptyIssue, errUnproven
	}
	event, issue, current, err := s.KeyedCreateProjection(ctx, tx, b.ProjectID, eventUID)
	if err != nil || !sameKeyedBinding(b, current) || event.UID != r.EventUID || event.ProjectID != project.ID || event.ContentHash != r.ContentHash || !validCreateEvent(event, r.Authority, r.IssueUID) {
		return emptyEvent, emptyIssue, errUnproven
	}
	if issue.DeletedAt != nil || issue.UID != r.IssueUID || issue.ProjectID != project.ID || issue.ProjectUID != project.UID || (event.IssueID != nil && *event.IssueID != issue.ID) || (event.IssueShortID != nil && *event.IssueShortID != issue.ShortID) {
		return emptyEvent, emptyIssue, errUnproven
	}
	var payload struct {
		Key         string `json:"idempotency_key"`
		Fingerprint string `json:"idempotency_fingerprint"`
	}
	if json.Unmarshal([]byte(event.Payload), &payload) != nil || payload.Key != d.Key || payload.Fingerprint != r.Fingerprint || !compatibleKeyedFingerprint(d, payload.Fingerprint) {
		return emptyEvent, emptyIssue, errUnproven
	}
	if err := tx.Commit(); err != nil {
		return emptyEvent, emptyIssue, errUnproven
	}
	return event, issue, nil
}
