package sqlitestore

import (
	"context"
	"database/sql"

	"go.kenn.io/kata/internal/db"
)

func federationLinkHistory(ctx context.Context, tx *sql.Tx, projects []int64, scope db.FederationLinkScope) ([]db.FederationLinkOperation, bool, error) {
	return db.IndexedFederationLinks(ctx, tx, projects, scope)
}
