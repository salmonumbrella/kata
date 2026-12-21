package pgstore

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
)

func TestVerifyFederationAuthorizesWholeGroupBeforeRepair(t *testing.T) {
	ctx := t.Context()
	f := newFederationGroupFixture(t)
	f.seedIssue(t, f.first, 1)
	denied := errors.New("denied")
	check, err := f.store.VerifyFederation(ctx, f.first.ID, true, true, func(_ context.Context, id int64) error {
		if id == f.second.ID {
			return denied
		}
		return nil
	})
	require.ErrorIs(t, err, denied)
	require.Equal(t, db.FederationVerification{}, check)
	allow := func(context.Context, int64) error { return nil }
	check, err = f.store.VerifyFederation(ctx, f.first.ID, true, false, allow)
	require.NoError(t, err)
	require.Contains(t, check.Drift, "issues")
	require.ElementsMatch(t, []string{f.first.Name, f.second.Name}, check.Projects)
	ctx, capture := db.WithFederationMoveResetCapture(ctx)
	check, err = f.store.VerifyFederation(ctx, f.first.ID, true, true, allow)
	require.NoError(t, err)
	require.True(t, check.Repaired)
	require.Len(t, capture.Resets, 2)
	for _, p := range []db.Project{f.first, f.second} {
		cursor, err := f.store.attributionUIResetAfter(ctx, 0, p.ID)
		require.NoError(t, err)
		require.Positive(t, cursor)
		require.Contains(t, capture.Resets, db.FederationProjectReset{ProjectID: p.ID, EventID: cursor})
	}
	check, err = f.store.VerifyFederation(ctx, f.first.ID, true, true, allow)
	require.NoError(t, err)
	require.Empty(t, check.Drift)
	require.False(t, check.Repaired)
}

func TestVerifyFederationEvictsStaleCheckpointAndCandidate(t *testing.T) {
	ctx := t.Context()
	f := newFederationGroupFixture(t)
	uid := f.seedIssue(t, f.first, 1)
	require.NoError(t, f.store.MaterializeFederatedProject(ctx, f.first.ID))
	_, err := f.store.ExecContext(ctx, `INSERT INTO federation_issue_folds(issue_uid,covered_id,state)
 SELECT issue_uid,id,'{}' FROM events WHERE issue_uid=$1 AND type='issue.snapshot'
 ON CONFLICT(issue_uid) DO UPDATE SET state='{}'`, uid)
	require.NoError(t, err)
	_, err = f.store.ExecContext(ctx, `INSERT INTO federation_link_candidates(event_uid,from_uid,type,to_uid)
 SELECT uid,issue_uid,'blocks',issue_uid FROM events WHERE issue_uid=$1 AND type='issue.snapshot'`, uid)
	require.NoError(t, err)
	allow := func(context.Context, int64) error { return nil }
	_, err = f.store.VerifyFederation(ctx, f.first.ID, false, true, allow)
	require.ErrorIs(t, err, db.ErrFederationRepairRequiresGroup)
	report, err := f.store.VerifyFederation(ctx, f.first.ID, true, true, allow)
	require.NoError(t, err)
	require.Contains(t, report.Drift, "federation_issue_folds")
	require.Contains(t, report.Drift, "federation_link_candidates")
	require.True(t, report.Repaired)
	again, err := f.store.VerifyFederation(ctx, f.first.ID, true, true, allow)
	require.NoError(t, err)
	require.Empty(t, again.Drift)
	require.False(t, again.Repaired)
}

// BenchmarkVerifyFederation measures clean verification and full replay.
func BenchmarkVerifyFederation(b *testing.B) {
	dbtest.BenchmarkVerifyFederation(b, issueFoldFixture, federationFoldEvents)
}
