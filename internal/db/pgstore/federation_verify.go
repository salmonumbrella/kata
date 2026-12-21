package pgstore

import (
	"context"
	"database/sql"

	"go.kenn.io/kata/internal/db"
)

// VerifyFederation checks retained history and revalidates drift under the
// writer fence before applying an explicitly requested repair.
func (s *Store) VerifyFederation(ctx context.Context, projectID int64, group, repair bool, authorize func(context.Context, int64) error) (db.FederationVerification, error) {
	v := db.FederationVerifier{
		Group: verificationGroup, Events: federationFoldEvents, Issues: verificationIssues,
		Reset: reserveAttributionUIResetTx, Links: verificationLinks, Scan: scanFederationFoldEvents, Apply: s.materializeFederatedProjectTx,
	}
	var report db.FederationVerification
	check := func() error {
		tx, err := s.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		report, err = v.Compare(ctx, tx, projectID, group, false, authorize)
		return err
	}
	if err := check(); err != nil {
		return db.FederationVerification{}, err
	}
	if !repair || len(report.Drift) == 0 {
		return report, nil
	}
	ctx = withProjectAccessFence(ctx, true)
	var resets *db.FederationMoveResetCapture
	err := s.withSerializableTx(ctx, func(tx *sql.Tx) error {
		var applyCtx context.Context
		applyCtx, resets = db.WithFederationMoveResetCapture(ctx)
		var err error
		report, err = v.Compare(applyCtx, tx, projectID, group, true, authorize)
		return err
	})
	if err != nil {
		return db.FederationVerification{}, err
	}
	if resets != nil {
		db.CommitFederationMoveResets(ctx, resets.Resets)
	}
	return report, nil
}

func verificationGroup(ctx context.Context, tx *sql.Tx, id int64) ([]int64, error) {
	binding, err := scanFederationBinding(tx.QueryRowContext(ctx, federationBindingSelect+` WHERE project_id=$1`, id))
	if err != nil {
		return nil, err
	}
	return federationBindingGroupProjectIDsWithLock(ctx, tx, binding, false)
}

func verificationIssues(ctx context.Context, tx *sql.Tx, id int64, fold db.FoldProjection) (bool, error) {
	rows, err := federatedIssueRowsByUID(ctx, tx, id)
	if err != nil || len(rows) != len(fold.Issues) {
		return false, err
	}
	for uid, issue := range fold.Issues {
		row, ok := rows[uid]
		if !ok {
			return false, nil
		}
		shortID, err := resolveFederatedIssueShortID(ctx, tx, id, issue, row, true)
		if err != nil {
			return false, err
		}
		metadata := string(fold.IssueMetadata[uid])
		if metadata == "" {
			metadata = "{}"
		}
		updated := issue.UpdatedAt
		if updated == "" {
			updated = issue.CreatedAt
		}
		var same bool
		err = tx.QueryRowContext(ctx, `SELECT ROW(short_id,title,body,status,closed_reason,owner,
assignment_expires_on,priority,author,created_at,updated_at,closed_at,deleted_at,metadata)
IS NOT DISTINCT FROM ROW($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14) FROM issues WHERE id=$15`,
			shortID, issue.Title, issue.Body, nonEmptyFederationStatus(issue.Status), issue.ClosedReason,
			issue.Owner, issue.AssignmentExpiresOn, issue.Priority, nonEmptyFederationAuthor(issue.Author),
			nonEmptyFederationTime(issue.CreatedAt), nonEmptyFederationTime(updated),
			optionalFederationString(issue.ClosedAt), optionalFederationString(issue.DeletedAt), metadata, row.id).Scan(&same)
		if err != nil || !same {
			return false, err
		}
	}
	return true, nil
}

func verificationLinks(ctx context.Context, tx *sql.Tx, members, ids []int64) (db.FederationLinkVerification, error) {
	events, err := federationFoldEventsForProjects(ctx, tx, members, db.FederationLinkAffectingEventTypes())
	if err != nil {
		return db.FederationLinkVerification{}, err
	}
	events, err = filterRelayCrossProjectLinkEvents(ctx, tx, members, events)
	if err != nil {
		return db.FederationLinkVerification{}, err
	}
	fold := db.FoldEvents(events)
	issues, err := federationGroupIssueIDs(ctx, tx, ids, 0, nil, nil)
	if err != nil {
		return db.FederationLinkVerification{}, err
	}
	rows, err := federatedLinkRows(ctx, tx, ids)
	if err != nil {
		return db.FederationLinkVerification{}, err
	}
	matches := db.FederationLinksMatch(fold, issues, len(rows), func(key db.FoldLinkKey, from, to int64, author, created string) bool {
		row, ok := rows[key]
		return ok && row.fromID == from && row.toID == to && row.author == author &&
			(created == "" || db.SameFederatedTimestamp(row.createdAt, created))
	})
	return db.FederationLinkVerification{Matches: matches, Issues: issues, States: fold.Links}, nil
}
