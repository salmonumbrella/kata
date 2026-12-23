package pgstore

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"fmt"

	"go.kenn.io/kata/internal/db"
)

func collectEventIDs(rows *sql.Rows) ([]int64, error) {
	defer func() { _ = rows.Close() }()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, mapSQLError(err, nil)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, mapSQLError(err, nil)
	}
	return ids, nil
}

// recomputeEventContentHashesTx repairs retained envelopes whose canonical
// project or issue UID inputs changed in the same transaction.
func recomputeEventContentHashesTx[K int64 | string](ctx context.Context, tx *sql.Tx, ids []K) error {
	const columns = `
SELECT e.uid, e.origin_instance_uid, p.uid, e.project_name,
       e.issue_uid, e.related_issue_uid, e.type, e.actor,
       e.hlc_physical_ms, e.hlc_counter, e.created_at, e.payload
`
	load, save := columns+`  FROM events e
  JOIN projects p ON p.id = e.project_id
 WHERE e.id = $1`, `UPDATE events SET content_hash = $1 WHERE id = $2`
	var key K
	if _, history := any(key).(string); history {
		load, save = columns+`  FROM federation_history_events e
  JOIN projects p ON p.id = e.project_id
 WHERE e.uid = $1`, `UPDATE federation_history_events SET content_hash = $1 WHERE uid = $2`
	}
	seen := make(map[K]struct{}, len(ids))
	for _, id := range ids {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		var input db.EventHashInput
		var payload string
		err := tx.QueryRowContext(ctx, load, id).Scan(
			&input.UID, &input.OriginInstanceUID, &input.ProjectUID, &input.ProjectName,
			&input.IssueUID, &input.RelatedIssueUID, &input.Type, &input.Actor,
			&input.HLCPhysicalMS, &input.HLCCounter, &input.CreatedAt, &payload,
		)
		if err != nil {
			return mapSQLError(err, nil)
		}
		input.Payload = jsontext.Value(payload)
		hash, err := db.EventContentHash(input)
		if err != nil {
			return fmt.Errorf("rehash retained event %v: %w", id, err)
		}
		if _, err := tx.ExecContext(ctx, save, hash, id); err != nil {
			return mapSQLError(err, nil)
		}
	}
	return nil
}
