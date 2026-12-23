package sqlitestore

import (
	"context"
	"database/sql"
	"errors"

	"go.kenn.io/kata/internal/db"
)

// VerifyFederatedProject replays a project and commits only requested repairs.
func (s *Store) VerifyFederatedProject(ctx context.Context, projectID int64, repair bool) (db.FederationVerification, error) {
	var result db.FederationVerification
	ctx = withOwnershipFence(ctx)
	err := s.RetryTransient(ctx, func() error {
		return s.withFederationMaterialization(ctx, func(apply context.Context, tx *sql.Tx) error {
			var err error
			result, err = db.VerifyFederationTx(apply, tx, repair, federationBindingGroupProjectIDs, func(before db.BeforeFederationRebuild) error {
				// An empty accepted set skips cron replay.
				return s.materializeFederatedProjectScopedTx(apply, tx, projectID, federatedMaterializeOptions{reconcileLinks: true, acceptedEventUIDs: []string{}, beforeRebuild: before})
			}, func() (int64, error) {
				cursor, err := reserveEventSequence(apply, tx, true)
				return cursor.Int64, err
			})
			return err
		})
	})
	if errors.Is(err, db.ErrVerificationRollback) {
		return result, nil
	}
	return result, err
}
