package todoistsync

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest/syncfixture"
)

func TestLinkOnlyConfigRoundTrip(t *testing.T) {
	syncfixture.AssertLinkOnlyConfigRoundTrip(t, testConfig(), EncodeConfig, DecodeConfig)
}

func TestLinkOnlyAdapterRead(t *testing.T) {
	f := newAPIFixture(t)
	c := f.cfg()
	raw, err := EncodeConfig(c)
	require.NoError(t, err)
	raw, err = db.WithLinkOnly(raw)
	require.NoError(t, err)
	b := db.IssueSyncBinding{Provider: "todoist", SourceKey: c.SourceKey(), RemoteID: c.RemoteID(), Config: raw}
	run, err := NewAdapter(nil, f.client()).OpenStatus(t.Context(), b, time.Time{})
	require.NoError(t, err)
	obs, err := run.ReadStatus(t.Context(), db.IssueStatusMapping{Mapping: db.ImportMapping{ExternalID: "task:" + f.row.ID}})
	require.NoError(t, err)
	require.Equal(t, "open", obs.Status)
}
