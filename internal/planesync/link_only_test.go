package planesync

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest/syncfixture"
	"go.kenn.io/kata/internal/issuesync"
)

func TestLinkOnlyConfigRoundTrip(t *testing.T) {
	syncfixture.AssertLinkOnlyConfigRoundTrip(t, testConfig(), EncodeConfig, DecodeConfig)
}

type linkedStatusSource struct {
	*adapterSession
	itemID string
}

func (s *linkedStatusSource) ForRun(ctx context.Context, _ Config) (Session, error) {
	return s, ctx.Err()
}
func (s *linkedStatusSource) ReadStatus(_ context.Context, _ Config, id string) (issuesync.StatusObservation, error) {
	s.itemID = id
	return issuesync.StatusObservation{Status: "open"}, nil
}
func (s *linkedStatusSource) WriteStatus(context.Context, Config, string, string, func() error) (issuesync.StatusObservation, error) {
	panic("unexpected write")
}

func TestLinkOnlyAdapterRead(t *testing.T) {
	c := testConfig()
	raw, err := EncodeConfig(c)
	require.NoError(t, err)
	raw, err = db.WithLinkOnly(raw)
	require.NoError(t, err)
	source := &linkedStatusSource{adapterSession: newAdapterSession()}
	b := db.IssueSyncBinding{Provider: "plane", SourceKey: c.SourceKey(), RemoteID: c.RemoteID(), Config: raw}
	run, err := NewAdapter(nil, source).OpenStatus(t.Context(), b, time.Time{})
	require.NoError(t, err)
	obs, err := run.ReadStatus(t.Context(), db.IssueStatusMapping{Mapping: db.ImportMapping{ExternalID: "work-item:" + testItemID}})
	require.NoError(t, err)
	require.Equal(t, "open", obs.Status)
	require.Equal(t, testItemID, source.itemID)
}
