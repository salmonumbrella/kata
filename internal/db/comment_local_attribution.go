package db

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"strings"
)

// CommentLocalAttribution is local display metadata, never a portable receipt.
type CommentLocalAttribution struct {
	CreationIssueID int64  `json:"-"`
	Model           string `json:"model"`
	Harness         string `json:"harness"`
	MatchedBy       string `json:"matched_by"`
}

type commentAttributionAuthorityKey struct{}

// CommentAttributionAuthority independently authorizes the current creation
// event project and issue in the supplied transaction. Implementations must
// account for project merges and deny when provenance cannot be established.
type CommentAttributionAuthority func(context.Context, *sql.Tx, string, string) (bool, error)

// WithCommentAttributionAuthority explicitly supplies authority for local reads.
// Without it hydration fails closed. A successful destination read is not proof.
func WithCommentAttributionAuthority(ctx context.Context, check CommentAttributionAuthority) context.Context {
	return context.WithValue(ctx, commentAttributionAuthorityKey{}, check)
}

// HydrateCommentLocalAttributionTx attaches verified local creation metadata.
// It counts all creation candidates globally before evaluating authorization.
func HydrateCommentLocalAttributionTx(ctx context.Context, tx *sql.Tx, comments []*Comment, bind func(int) string, uidExpr string) error {
	uids := make([]string, 0, len(comments))
	seen := make(map[string]bool, len(comments))
	for _, comment := range comments {
		if comment == nil {
			continue
		}
		comment.LocalAttribution = nil
		if comment.UID != "" && !seen[comment.UID] {
			seen[comment.UID] = true
			uids = append(uids, comment.UID)
		}
	}
	if len(uids) == 0 {
		return nil
	}
	check, _ := ctx.Value(commentAttributionAuthorityKey{}).(CommentAttributionAuthority)
	if check == nil {
		return nil
	}
	spec, ok := selectedCommentSpecs[uidExpr]
	if !ok {
		return fmt.Errorf("unsupported comment uid expression %q", uidExpr)
	}
	encoded, err := json.Marshal(uids)
	if err != nil {
		return err
	}
	// #nosec G202 -- uidExpr is restricted to the selectedCommentSpecs allowlist; values are bound.
	query := fmt.Sprintf(spec.ctePrefix, bind(1)) + `, candidates AS (SELECT ` + uidExpr + ` AS uid, e.id FROM events e WHERE e.type='issue.commented' AND ` + uidExpr + ` IN (SELECT uid FROM selected)), unique_candidates AS (SELECT uid, MIN(id) AS id FROM candidates GROUP BY uid HAVING COUNT(*)=1) SELECT c.uid,p.uid,i.uid,i.id,e.model_lookup,e.model,e.harness,e.matched_by FROM unique_candidates c JOIN events e ON e.id=c.id JOIN projects p ON p.id=e.project_id AND p.deleted_at IS NULL JOIN issues i ON i.uid=e.issue_uid AND i.deleted_at IS NULL`
	rows, err := tx.QueryContext(ctx, query, string(encoded))
	if err != nil {
		return err
	}
	type candidate struct {
		uid, project, issue, lookup, model, harness, matched string
		issueID                                              int64
	}
	var candidates []candidate
	for rows.Next() {
		var c candidate
		var lookup, model, harness, matched sql.NullString
		if err = rows.Scan(&c.uid, &c.project, &c.issue, &c.issueID, &lookup, &model, &harness, &matched); err != nil {
			_ = rows.Close()
			return err
		}
		c.lookup, c.model, c.harness, c.matched = lookup.String, model.String, harness.String, matched.String
		candidates = append(candidates, c)
	}
	if err = rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err = rows.Close(); err != nil {
		return err
	}
	values := make(map[string]*CommentLocalAttribution)
	for _, c := range candidates {
		var state struct {
			State string `json:"state"`
		}
		if json.Unmarshal([]byte(c.lookup), &state) != nil || state.State != "verified" || strings.TrimSpace(c.model) == "" || strings.TrimSpace(c.harness) == "" || strings.TrimSpace(c.matched) == "" {
			continue
		}
		allowed, err := check(ctx, tx, c.project, c.issue)
		if err != nil {
			return err
		}
		if allowed {
			RecordExposedIssue(ctx, c.issueID)
			values[c.uid] = &CommentLocalAttribution{CreationIssueID: c.issueID, Model: c.model, Harness: c.harness, MatchedBy: c.matched}
		}
	}
	for _, comment := range comments {
		if comment != nil {
			comment.LocalAttribution = values[comment.UID]
		}
	}
	return nil
}
