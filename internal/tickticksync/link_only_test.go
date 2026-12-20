package tickticksync

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest/syncfixture"
)

func TestLinkOnlyConfigRoundTrip(t *testing.T) {
	syncfixture.AssertLinkOnlyConfigRoundTrip(t, Config{ProjectID: "project-1"}, EncodeConfig, DecodeConfig)
}

func TestLinkOnlyAdapterRead(t *testing.T) {
	client, _ := testClient(t, func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/open/v1/project/project-1" {
			return reply(200, `{"id":"project-1","kind":"TASK","permission":"write"}`), nil
		}
		return reply(200, `{"id":"task-1","projectId":"project-1","status":0}`), nil
	})
	c := Config{ProjectID: "project-1"}
	raw, err := EncodeConfig(c)
	require.NoError(t, err)
	raw, err = db.WithLinkOnly(raw)
	require.NoError(t, err)
	b := db.IssueSyncBinding{Provider: "ticktick", SourceKey: c.SourceKey(), RemoteID: c.RemoteID(), Config: raw}
	run, err := NewAdapter(nil, client).OpenStatus(t.Context(), b, time.Time{})
	require.NoError(t, err)
	obs, err := run.ReadStatus(t.Context(), db.IssueStatusMapping{Mapping: db.ImportMapping{ExternalID: "task:task-1"}})
	require.NoError(t, err)
	require.Equal(t, "open", obs.Status)
}
