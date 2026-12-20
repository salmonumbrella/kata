package notionsync

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest/syncfixture"
)

func TestLinkOnlyConfigRoundTrip(t *testing.T) {
	syncfixture.AssertLinkOnlyConfigRoundTrip(t, configFixture(t), EncodeConfig, DecodeConfig)
}

func TestLinkOnlyAdapterRead(t *testing.T) {
	c := configFixture(t)
	raw, err := EncodeConfig(c)
	require.NoError(t, err)
	raw, err = db.WithLinkOnly(raw)
	require.NoError(t, err)
	p := pageFixture()
	session := &statusAdapterSession{adapterSession: newAdapterSession(p)}
	b := db.IssueSyncBinding{Provider: "notion", SourceKey: "notion:" + c.DataSourceID, RemoteID: c.DataSourceID, Config: raw}
	run, err := NewAdapter(nil, session).OpenStatus(t.Context(), b, time.Time{})
	require.NoError(t, err)
	obs, err := run.ReadStatus(t.Context(), db.IssueStatusMapping{Mapping: db.ImportMapping{ExternalID: "page:" + p.Page.ID}})
	require.NoError(t, err)
	require.Equal(t, "closed", obs.Status)
	require.Equal(t, p.Page.ID, session.page)
}
