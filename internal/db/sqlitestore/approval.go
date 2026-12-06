package sqlitestore

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.kenn.io/kata/internal/db"
)

// ApproveIssue records approval metadata for the current issue revision.
func (d *Store) ApproveIssue(ctx context.Context, p db.ApproveIssueParams) (db.ApproveIssueResult, error) {
	return retryWrite1(ctx, d, func() (db.ApproveIssueResult, error) { return d.approveIssue(ctx, p) })
}
func (d *Store) approveIssue(ctx context.Context, p db.ApproveIssueParams) (db.ApproveIssueResult, error) {
	if strings.TrimSpace(p.Actor) == "" {
		return db.ApproveIssueResult{}, errors.New("approval actor is required")
	}
	tx, e := d.BeginTx(ctx, nil)
	if e != nil {
		return db.ApproveIssueResult{}, e
	}
	defer func() { _ = tx.Rollback() }()
	issue, project, e := lookupIssueForEvent(ctx, tx, p.IssueID)
	if e != nil {
		return db.ApproveIssueResult{}, e
	}
	if p.IfMatchRev != nil && *p.IfMatchRev != issue.Revision {
		return db.ApproveIssueResult{}, &db.RevisionConflictError{CurrentRevision: issue.Revision}
	}
	md := map[string]jsontext.Value{}
	if len(issue.Metadata) > 0 {
		if e = json.Unmarshal([]byte(issue.Metadata), &md); e != nil {
			return db.ApproveIssueResult{}, e
		}
	}
	next := issue.Revision + 1
	at := time.Now().UTC().Format(time.RFC3339Nano)
	b, _ := json.Marshal(p.Actor)
	md["approval.by"] = jsontext.Value(b)
	md["approval.revision"] = jsontext.Value(fmt.Sprintf("%d", next))
	b, _ = json.Marshal(at)
	md["approval.at"] = jsontext.Value(b)
	md["approval.stale"] = jsontext.Value("false")
	raw, e := json.Marshal(md, json.Deterministic(true))
	if e != nil {
		return db.ApproveIssueResult{}, e
	}
	if _, e = tx.ExecContext(ctx, `UPDATE issues SET metadata=?, revision=?, updated_at=? WHERE id=?`, string(raw), next, at, issue.ID); e != nil {
		return db.ApproveIssueResult{}, e
	}
	payload, _ := json.Marshal(map[string]any{"revision": next, "message": p.Message})
	ev, e := d.insertEventTx(ctx, tx, eventInsert{ProjectID: issue.ProjectID, ProjectName: project, IssueID: &issue.ID, Type: "issue.approved", Actor: p.Actor, Payload: string(payload)})
	if e != nil {
		return db.ApproveIssueResult{}, e
	}
	updated, e := issueByIDTx(ctx, tx, issue.ID)
	if e != nil {
		return db.ApproveIssueResult{}, e
	}
	if e = tx.Commit(); e != nil {
		return db.ApproveIssueResult{}, e
	}
	return db.ApproveIssueResult{Issue: updated, Event: ev}, nil
}
