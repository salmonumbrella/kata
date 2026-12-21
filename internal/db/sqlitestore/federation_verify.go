package sqlitestore

import (
	"context"
	"database/sql"
	"slices"

	"go.kenn.io/kata/internal/db"
)

// VerifyFederation checks retained history and revalidates drift under the
// writer fence before applying an explicitly requested repair.
func (d *Store) VerifyFederation(ctx context.Context, projectID int64, group, repair bool, authorize func(context.Context, int64) error) (db.FederationVerification, error) {
	v := db.FederationVerifier{
		Group: verificationGroup, Events: federationFoldEvents, Issues: verificationIssues,
		Reset: reserveAttributionUIResetTx, Links: verificationLinks, Scan: scanFederationFoldEvents, Apply: d.materializeFederatedProjectTx,
	}
	var report db.FederationVerification
	check := func() error {
		tx, err := d.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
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
	err := d.RetryTransient(ctx, func() error {
		return d.withFederationMaterialization(ctx, func(ctx context.Context, tx *sql.Tx) error {
			if err := db.LockCronProject(ctx, tx, projectID); err != nil {
				return err
			}
			var err error
			report, err = v.Compare(ctx, tx, projectID, group, true, authorize)
			return err
		})
	})
	if err != nil {
		return db.FederationVerification{}, err
	}
	return report, nil
}

func verificationGroup(ctx context.Context, tx *sql.Tx, id int64) ([]int64, error) {
	binding, err := federationBindingByProject(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	return federationBindingGroupProjectIDs(ctx, tx, binding)
}

func verificationIssues(ctx context.Context, tx *sql.Tx, id int64, fold db.FoldProjection) (bool, error) {
	rows, err := federatedIssueRowsByUID(ctx, tx, id, nil)
	if err != nil || len(rows) != len(fold.Issues) {
		return false, err
	}
	for uid, issue := range fold.Issues {
		row, ok := rows[uid]
		if !ok {
			return false, nil
		}
		shortID, err := resolveFederatedIssueShortID(ctx, tx, id, uid, issue.ShortID, &row)
		if err != nil {
			return false, err
		}
		values, err := federatedIssueValues(issue, shortID, fold.IssueMetadata[uid])
		if err != nil || !slices.Equal(values, row.values) {
			return false, err
		}
	}
	return true, nil
}

func verificationLinks(ctx context.Context, tx *sql.Tx, members, ids []int64) (db.FederationLinkVerification, error) {
	fold, err := federationGroupFoldProjection(ctx, tx, members)
	if err != nil {
		return db.FederationLinkVerification{}, err
	}
	issues, err := federationGroupIssueIDs(ctx, tx, ids, 0, nil, nil, nil)
	if err != nil {
		return db.FederationLinkVerification{}, err
	}
	rows, err := federatedLinkRows(ctx, tx, ids, nil)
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
