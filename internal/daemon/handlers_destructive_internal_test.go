package daemon

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestRefreshFederationBaselineAfterPurgeIgnoresCanceledRequestContext(t *testing.T) {
	store := openClaimGateHelperDB(t)
	project, _ := createClaimGateHelperIssue(t, store)
	enableClaimGateHelperHub(t, store, project.ID)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	err := refreshFederationBaselineAfterPurge(ctx, ServerConfig{DB: store}, project.ID, "agent")

	require.NoError(t, err)
}

func TestDeferredPurgeBaselineRequiresUnsignedWorker(t *testing.T) {
	ctx := t.Context()
	cfg := ServerConfig{
		DB:                    openClaimGateHelperDB(t),
		DeferPurgeBaseline:    func() bool { return true },
		FederationWakeProject: func(int64) {},
	}
	require.True(t, deferPurgeBaseline(ctx, cfg))
	require.False(t, deferPurgeBaseline(db.WithRootAttribution(ctx, db.RootAttributionSigner{}, "operator"), cfg))
	require.False(t, deferPurgeBaseline(db.WithOwnerRootAttribution(ctx, db.RootAttributionSigner{}), cfg))
	cfg.RootSigning = &RootSigning{}
	require.False(t, deferPurgeBaseline(ctx, cfg))
	cfg.RootSigning = nil
	cfg.DeferPurgeBaseline = func() bool { return false }
	require.False(t, deferPurgeBaseline(ctx, cfg))
}

type workerDuringResetCheck struct {
	db.Storage
	work    db.PurgeBaselineStore
	horizon int64
}

func (s *workerDuringResetCheck) PurgeResetCheck(ctx context.Context, after, projectID int64) (int64, error) {
	reset, err := s.Storage.PurgeResetCheck(ctx, after, projectID)
	if err != nil || reset == 0 {
		return reset, err
	}
	if err := s.work.RefreshPendingPurgeBaseline(ctx, projectID); err != nil {
		return 0, err
	}
	binding, err := s.FederationBindingByProject(ctx, projectID)
	s.horizon = binding.ReplayHorizonEventID
	return reset, err
}

func TestProjectFederationBodyUsesBaselinePublishedDuringResetCheck(t *testing.T) {
	ctx := t.Context()
	store := openClaimGateHelperDB(t)
	project, issue := createClaimGateHelperIssue(t, store)
	_, err := store.EnableProjectFederation(ctx, project.ID, "worker")
	require.NoError(t, err)
	log, err := store.PurgeIssue(db.WithDeferredPurgeBaseline(ctx), issue.ID, "worker", nil)
	require.NoError(t, err)
	require.NotNil(t, log.PurgeResetAfterEventID)
	interleaved := &workerDuringResetCheck{Storage: store, work: store}
	body, err := projectFederationBody(ctx, interleaved, project.ID)
	require.NoError(t, err)
	require.Greater(t, interleaved.horizon, *log.PurgeResetAfterEventID)
	require.Equal(t, interleaved.horizon, body.ReplayHorizonEventID)
}
