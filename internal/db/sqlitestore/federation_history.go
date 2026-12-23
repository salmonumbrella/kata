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
	return db.SaveFederationHistory(ctx, s.DB, false, b, after, next, page, msg)
}

func (s *Store) FederationHistoryCount(ctx context.Context, uid string) (int64, error) {
	return db.FederationHistoryCount(ctx, s.DB, uid)
}
func (s *Store) FederationHistoryStart(ctx context.Context, id int64) (string, error) {
	return db.FederationHistoryStart(ctx, s.DB, id)
}
