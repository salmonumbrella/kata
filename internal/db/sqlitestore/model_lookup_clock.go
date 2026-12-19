package sqlitestore

import (
	"context"
	"fmt"
	"time"
)

// modelLookupClockTx reads the database clock on the transaction's connection.
func modelLookupClockTx(ctx context.Context, tx claimStore) (time.Time, error) {
	var stamp string
	if err := tx.QueryRowContext(ctx, `SELECT strftime('%Y-%m-%dT%H:%M:%fZ','now')`).Scan(&stamp); err != nil {
		return time.Time{}, fmt.Errorf("read model lookup clock: %w", err)
	}
	now, err := time.Parse("2006-01-02T15:04:05.000Z", stamp)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse model lookup clock: %w", err)
	}
	return now, nil
}
