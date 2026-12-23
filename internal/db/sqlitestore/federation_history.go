package sqlitestore

import (
	"context"
	"go.kenn.io/kata/internal/db"
)

func (s *Store) RequestFederationHistory(ctx context.Context, id int64) error {
	return db.RequestFederationHistory(ctx, s.DB, id)
}
func (s *Store) FederationHistory(ctx context.Context, id int64) (db.HistoryStatus, error) {
	return db.FederationHistory(ctx, s.DB, id)
}
func (s *Store) SaveFederationHistory(ctx context.Context, b db.FederationBinding, after, next int64, page []db.HistoryEvent, msg string) error {
	return db.SaveFederationHistory(ctx, s.DB, b, after, next, page, msg)
}

func (s *Store) FederationHistoryCount(ctx context.Context, uid string) (int64, error) {
	var count int64
	err := s.QueryRowContext(ctx, `SELECT count(*) FROM federation_history_events WHERE issue_uid=$1 OR related_issue_uid=$1`, uid).Scan(&count)
	return count, err
}
