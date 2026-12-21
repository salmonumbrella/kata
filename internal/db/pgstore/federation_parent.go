package pgstore

import (
	"context"
	"database/sql"

	"go.kenn.io/kata/internal/db"
)

// The scoped projection already fetched the accepted batch. Fall back if
// any accepted UID was absent (for example, after a relocation).
func acceptedLinkScope(events []db.FoldEvent, accepted []string) db.FederationLinkScope {
	if len(accepted) == 0 {
		return nil
	}
	pending := make(map[string]bool, len(accepted))
	for _, uid := range accepted {
		pending[uid] = true
	}
	fresh := make([]db.FoldEvent, 0, len(accepted))
	for _, event := range events {
		if pending[event.UID] {
			fresh = append(fresh, event)
			delete(pending, event.UID)
		}
	}
	if len(pending) > 0 {
		return nil
	}
	return db.FederationLinkScopeFor(fresh)
}
func federationLinkHistory(ctx context.Context, tx *sql.Tx, projects []int64, scope db.FederationLinkScope) ([]db.FederationLinkOperation, bool, error) {
	return db.IndexedFederationLinks(ctx, tx, projects, scope)
}
