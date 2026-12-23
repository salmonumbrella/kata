package pgstore

import (
	"context"
	"database/sql"
	"errors"

	"go.kenn.io/kata/internal/db"
)

// VerifyFederatedProject replays a project and commits only requested repairs.
func (s *Store) VerifyFederatedProject(ctx context.Context, projectID int64, repair bool) (db.FederationVerification, error) {
	var result db.FederationVerification
	ctx = withProjectAccessFence(ctx, true)
	var resets *db.FederationMoveResetCapture
	err := s.withSerializableTx(ctx, func(tx *sql.Tx) error {
		apply, capture := db.WithFederationMoveResetCapture(ctx)
		resets = capture

		var err error
		result, err = db.VerifyFederationTx(apply, tx, repair, federationBindingGroupProjectIDs, func(before db.BeforeFederationRebuild) error {
			// An empty accepted set skips cron replay.
			return s.materializeFederatedProjectScopedTx(apply, tx, projectID, federatedMaterializeOptions{reconcileLinks: true, acceptedEventUIDs: []string{}, beforeRebuild: before})
		}, func() (int64, error) {
			return reserveResetCursor(apply, tx)
		})
		return err
	})
	if err == nil && resets != nil {
		db.CommitFederationMoveResets(ctx, resets.Resets)
	}
	if errors.Is(err, db.ErrVerificationRollback) {
		return result, nil
	}
	return result, err
}
