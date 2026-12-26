package jirasync

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
)

func TestAdapterRejectsBindingOriginBeforeCredentials(t *testing.T) {
	reads := 0
	client, err := NewClient(config.JiraSyncConfig{BaseURL: "https://jira.example"}, func(string) (string, bool) { reads++; return "dummy", true })
	require.NoError(t, err)
	c := Config{BaseURL: "https://other.example", ProjectID: "10000"}
	raw, err := EncodeConfig(c)
	require.NoError(t, err)
	_, err = (&Adapter{Client: client}).Prepare(t.Context(), db.IssueSyncBinding{Provider: "jira", Config: raw, SourceKey: c.SourceKey(), RemoteID: c.ProjectID}, time.Now())
	require.Error(t, err)
	require.Zero(t, reads)
}
