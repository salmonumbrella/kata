package sqlitestore

import (
	"database/sql"
	"strings"

	"go.kenn.io/kata/internal/db"
)

// localEventSelect adds local-only attribution without changing portable event queries.
func localEventSelect(query string) string {
	return strings.Replace(query, "e.content_hash, e.created_at", "e.content_hash, e.created_at, e.model, e.harness, e.matched_by", 1)
}

type localEventScanner struct {
	rows                      *sql.Rows
	model, harness, matchedBy sql.NullString
}

func (s *localEventScanner) Scan(dest ...any) error {
	return s.rows.Scan(append(dest, &s.model, &s.harness, &s.matchedBy)...)
}
func scanLocalEvent(rows *sql.Rows) (db.Event, error) {
	s := &localEventScanner{rows: rows}
	event, err := scanEvent(s)
	event.Model, event.Harness, event.MatchedBy = s.model.String, s.harness.String, s.matchedBy.String
	return event, err
}
