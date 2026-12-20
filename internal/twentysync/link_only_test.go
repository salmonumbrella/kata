package twentysync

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
	c := testConfig()
	raw, err := EncodeConfig(c)
	require.NoError(t, err)
	raw, err = db.WithLinkOnly(raw)
	require.NoError(t, err)
	source := newAdapterSource(time.Now())
	b := db.IssueSyncBinding{Provider: "twenty", SourceKey: c.SourceKey(), RemoteID: c.RemoteID(), Config: raw}
	run, err := NewAdapter(nil, source).OpenStatus(t.Context(), b, time.Time{})
	require.NoError(t, err)
	obs, err := run.ReadStatus(t.Context(), db.IssueStatusMapping{Mapping: db.ImportMapping{ExternalID: "task:" + taskID}})
	require.NoError(t, err)
	require.Equal(t, "open", obs.Status)
}
