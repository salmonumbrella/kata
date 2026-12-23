package db

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"hash"
	"maps"
	"slices"
	"strings"
)

// FederationVerification reports differences found by replaying retained events.
type FederationVerification struct {
	Drift    []FederationDrift `json:"drift"`
	Repaired bool              `json:"repaired"`
}

// FederationDrift identifies a changed row category in one project.
type FederationDrift struct {
	Kind    string `json:"kind"`
	Project string `json:"project"`
}

// ErrVerificationRollback discards a successful preview or no-op rebuild.
var ErrVerificationRollback = errors.New("roll back federation verification")

// The first value is metadata, or NULL for rows without metadata. Order by
// stable identities so a rebuilt row's local ID cannot affect the digest.
var verificationQueries = []struct{ kind, query string }{
	{"issues", `SELECT p.id,p.uid,p.name,i.metadata,i.uid,i.short_id,i.title,i.body,i.status,i.closed_reason,i.owner,i.assignment_expires_on,
        i.priority,i.author,i.created_at,i.closed_at,i.deleted_at
 FROM issues i
 JOIN projects p ON p.id=i.project_id
 WHERE p.id IN (%s)
 ORDER BY p.id,i.uid`},
	{"comments", `SELECT p.id,p.uid,p.name,NULL,c.uid,i.uid,c.author,c.body,c.created_at,c.teammate,c.reply_to_uid,c.reply_kind,c.edited_at
 FROM comments c
 JOIN issues i ON i.id=c.issue_id
 JOIN projects p ON p.id=i.project_id
 WHERE p.id IN (%s)
 ORDER BY p.id,c.uid`},
	{"labels", `SELECT p.id,p.uid,p.name,NULL,i.uid,l.label
 FROM issue_labels l
 JOIN issues i ON i.id=l.issue_id
 JOIN projects p ON p.id=i.project_id
 WHERE p.id IN (%s)
 ORDER BY p.id,i.uid,l.label`},
	{"links", `SELECT p.id,p.uid,p.name,NULL,l.from_issue_uid,l.to_issue_uid,l.type,l.author,l.created_at
 FROM links l
 JOIN issues a ON a.id=l.from_issue_id
 JOIN issues b ON b.id=l.to_issue_id
 JOIN projects p ON p.id IN (a.project_id,b.project_id)
 WHERE p.id IN (%s)
 ORDER BY p.id,l.from_issue_uid,l.to_issue_uid,l.type`},
	{"project_metadata", `SELECT p.id,p.uid,p.name,p.metadata
 FROM projects p
 WHERE p.id IN (%s)
 ORDER BY p.id`},
}

type verificationScope struct {
	rows, links []int64
}

func (scope verificationScope) hashes(ctx context.Context, tx *sql.Tx) (map[FederationDrift]string, map[string]Project, error) {
	digests := map[FederationDrift]string{}
	projects := map[string]Project{}
	for _, q := range verificationQueries {
		ids := scope.rows
		if q.kind == "links" {
			ids = scope.links
		}
		args := make([]any, len(ids))
		for i, id := range ids {
			args[i] = id
		}
		query := strings.Replace(q.query, "%s", mcpEventPlaceholders(len(ids)), 1)
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, nil, fmt.Errorf("verify %s: %w", q.kind, err)
		}
		err = hashVerificationRows(rows, q.kind, digests, projects)
		err = errors.Join(err, rows.Close())
		if err != nil {
			return nil, nil, err
		}
	}
	return digests, projects, nil
}

func hashVerificationRows(rows *sql.Rows, kind string, digests map[FederationDrift]string, projects map[string]Project) error {
	cols, err := rows.Columns()
	if err != nil {
		return err
	}
	var p Project
	values := make([]sql.NullString, len(cols)-3)
	args := []any{&p.ID, &p.UID, &p.Name}
	for i := range values {
		args = append(args, &values[i])
	}
	var h hash.Hash
	var key FederationDrift
	for rows.Next() {
		if err := rows.Scan(args...); err != nil {
			return err
		}
		if h == nil || key.Project != p.Name {
			if h != nil {
				digests[key] = string(h.Sum(nil))
			}
			projects[p.Name] = p
			key = FederationDrift{Kind: kind, Project: p.Name}
			h = sha256.New()
		}
		if values[0].Valid {
			canonical, err := CanonicalEventJSON(jsontext.Value(values[0].String))
			if err != nil {
				return err
			}
			values[0].String = string(canonical)
		}
		for i, v := range values {
			// Events hold issue times to the millisecond; imported rows may be finer.
			if kind == "issues" && v.Valid && (cols[i+3] == "created_at" || cols[i+3] == "closed_at") {
				if at, err := ParseFederatedTimestamp(v.String); err == nil {
					v.String = at.UTC().Format(EventTimestampFormat)
				}
			}
			if v.Valid {
				_, _ = fmt.Fprintf(h, "%d:%s", len(v.String), v.String)
			} else {
				_, _ = fmt.Fprint(h, "-")
			}
		}
	}
	if h != nil {
		digests[key] = string(h.Sum(nil))
	}
	return rows.Err()
}

// BeforeFederationRebuild captures rows after move planning and before any rehoming.
type BeforeFederationRebuild func(FederationBinding, []int64) error

// Capture includes the projects losing issues without scheduling more rebuilds.
func (before BeforeFederationRebuild) Capture(binding FederationBinding, destinations []int64, decisions []FederatedMoveDecision) error {
	if before == nil {
		return nil
	}
	ids := slices.Clone(destinations)
	for _, move := range decisions {
		ids = append(ids, move.SourceID)
	}
	slices.Sort(ids)
	return before(binding, slices.Compact(ids))
}

// VerifyFederationTx compares a rebuild with the rows it replaces. The caller
// must roll back on ErrVerificationRollback and return the preview to the operator.
func VerifyFederationTx(ctx context.Context, tx *sql.Tx, repair bool, group func(context.Context, *sql.Tx, FederationBinding) ([]int64, error), rebuild func(BeforeFederationRebuild) error, reserve func() (int64, error)) (FederationVerification, error) {
	result := FederationVerification{Drift: []FederationDrift{}}
	var scope verificationScope
	var before map[FederationDrift]string
	var projects map[string]Project
	err := rebuild(func(binding FederationBinding, peers []int64) error {
		scope.rows = append([]int64{binding.ProjectID}, peers...)
		ids, err := group(ctx, tx, binding)
		if err != nil {
			return err
		}
		scope.links = append(ids, scope.rows...)
		before, projects, err = scope.hashes(ctx, tx)
		return err
	})
	if err != nil {
		return result, err
	}
	after, restored, err := scope.hashes(ctx, tx)
	if err != nil {
		return result, err
	}
	// A group peer may only appear once its missing link is restored.
	maps.Copy(projects, restored)
	for _, name := range slices.Sorted(maps.Keys(projects)) {
		for _, q := range verificationQueries {
			key := FederationDrift{Kind: q.kind, Project: name}
			if before[key] != after[key] {
				result.Drift = append(result.Drift, key)
			}
		}
	}
	if !repair || len(result.Drift) == 0 {
		return result, ErrVerificationRollback
	}
	for _, project := range projects {
		cursor, err := reserve()
		if err != nil {
			return result, err
		}
		if err := RecordFederationProjectUIReset(ctx, tx, project, cursor); err != nil {
			return result, err
		}
	}
	result.Repaired = true
	return result, nil
}
