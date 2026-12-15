package main

import (
	"encoding/json/jsontext"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReadyPriorityRejectsOldDaemonBeforeQuery(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/health", r.URL.Path, "must not fetch an unbounded queue")
		_, _ = w.Write([]byte(`{"ok":true,"api_schema_version":"0.40.0"}`))
	}))
	t.Cleanup(server.Close)

	_, _, err := executeRootCapture(t, contextWithBaseURL(t.Context(), server.URL),
		"ready", "--all", "--sort", "priority", "--limit", "1")
	var cliErr *cliError
	require.ErrorAs(t, err, &cliErr)
	assert.Equal(t, "daemon_api_too_old", cliErr.Code)
	assert.Contains(t, cliErr.Message, "requires daemon API 0.41.0 or newer")
}

func TestSelectNextReadyIssue(t *testing.T) {
	priority := func(value int64) *int64 { return &value }
	candidate := func(shortID string, p *int64) readyIssueForCLI {
		return readyIssueForCLI{
			Raw:      jsontext.Value(`{"short_id":"` + shortID + `"}`),
			ShortID:  shortID,
			Priority: p,
		}
	}

	tests := []struct {
		name       string
		candidates []readyIssueForCLI
		want       string
		wantFound  bool
	}{
		{name: "empty"},
		{
			name:       "first unprioritized",
			candidates: []readyIssueForCLI{candidate("first", nil), candidate("second", nil)},
			want:       "first",
			wantFound:  true,
		},
		{
			name:       "prioritized beats unprioritized",
			candidates: []readyIssueForCLI{candidate("unprioritized", nil), candidate("prioritized", priority(4))},
			want:       "prioritized",
			wantFound:  true,
		},
		{
			name: "lowest numeric priority wins",
			candidates: []readyIssueForCLI{
				candidate("p2", priority(2)),
				candidate("p1", priority(1)),
				candidate("p0", priority(0)),
			},
			want:      "p0",
			wantFound: true,
		},
		{
			name: "API order breaks equal priority ties",
			candidates: []readyIssueForCLI{
				candidate("first-p1", priority(1)),
				candidate("second-p1", priority(1)),
			},
			want:      "first-p1",
			wantFound: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, found := selectNextReadyIssue(tt.candidates)
			assert.Equal(t, tt.wantFound, found)
			assert.Equal(t, tt.want, got.ShortID)
		})
	}
}
