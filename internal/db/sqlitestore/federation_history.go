package sqlitestore

import (
	"context"

	"go.kenn.io/kata/internal/db"
)

// RequestFederationHistory queues a backfill without resetting existing progress.
func (s *Store) RequestFederationHistory(ctx context.Context, id int64) error {
	return db.RequestFederationHistory(ctx, s.DB, id)
}

// FederationHistory returns the project’s backfill status.
func (s *Store) FederationHistory(ctx context.Context, id int64) (db.HistoryStatus, error) {
	return db.FederationHistory(ctx, s.DB, id)
}

// SaveFederationHistory records a page and its cursor or a backfill error.
func (s *Store) SaveFederationHistory(ctx context.Context, b db.FederationBinding, after, next int64, page []db.HistoryEvent, msg string) error {
	return db.SaveFederationHistory(ctx, s.DB, false, b, after, next, page, msg)
}

// FederationHistoryCount counts archived events involving the issue in either role.
func (s *Store) FederationHistoryCount(ctx context.Context, uid string) (int64, error) {
	return db.FederationHistoryCount(ctx, s.DB, uid)
}

// FederationHistoryStart returns the date federation was last enabled or an empty string.
func (s *Store) FederationHistoryStart(ctx context.Context, id int64) (string, error) {
	return db.FederationHistoryStart(ctx, s.DB, id)
}
