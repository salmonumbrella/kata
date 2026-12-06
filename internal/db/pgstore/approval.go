package pgstore

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.kenn.io/kata/internal/db"
)

// ApproveIssue records approval metadata for the current issue revision.
func (s *Store) ApproveIssue(ctx context.Context, p db.ApproveIssueParams) (db.ApproveIssueResult, error) {
	if strings.TrimSpace(p.Actor) == "" {
		return db.ApproveIssueResult{}, errors.New("approval actor is required")
	}
	var out db.ApproveIssueResult
	e := s.withSerializableTx(ctx, func(tx *sql.Tx) error {
		cur, proj, e := lockedIssueTx(ctx, tx, p.IssueID, false)
		if e != nil {
			return e
		}
		if p.IfMatchRev != nil && *p.IfMatchRev != cur.Revision {
			return &db.RevisionConflictError{CurrentRevision: cur.Revision}
		}
		md := map[string]jsontext.Value{}
		if len(cur.Metadata) > 0 {
			if e = json.Unmarshal([]byte(cur.Metadata), &md); e != nil {
				return e
			}
		}
		next := cur.Revision + 1
		at := time.Now().UTC().Format(time.RFC3339Nano)
		b, _ := json.Marshal(p.Actor)
		md["approval.by"] = jsontext.Value(b)
		md["approval.revision"] = jsontext.Value(fmt.Sprintf("%d", next))
		b, _ = json.Marshal(at)
		md["approval.at"] = jsontext.Value(b)
		md["approval.stale"] = jsontext.Value("false")
		raw, e := json.Marshal(md, json.Deterministic(true))
		if e != nil {
			return e
		}
		if _, e = tx.ExecContext(ctx, `UPDATE issues SET metadata=$1, revision=$2, updated_at=$3 WHERE id=$4`, string(raw), next, at, cur.ID); e != nil {
			return mapSQLError(e, nil)
		}
		payload, _ := json.Marshal(map[string]any{"revision": next, "message": p.Message})
		out.Event, e = s.insertEventTx(ctx, tx, issueEventInput(cur, proj, "issue.approved", p.Actor, string(payload)))
		if e != nil {
			return e
		}
		out.Issue, e = scanIssue(ctx, tx.QueryRowContext(ctx, issueSelect+` WHERE i.id=$1`, cur.ID))
		return e
	})
	return out, e
}
