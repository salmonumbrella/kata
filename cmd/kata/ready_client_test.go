package main

import (
	"bytes"
	"encoding/json/jsontext"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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

func TestReady_JSONPreservesUnknownFields(t *testing.T) {
	result, err := decodeReadyResult([]byte(`{"extra":42,"issues":[{"short_id":"abc4","new_field":true},{"short_id":"def7"}]}`))
	require.NoError(t, err)
	result.Issues = result.Issues[:1]

	var out bytes.Buffer
	require.NoError(t, result.writeJSON(&out, false))
	assert.JSONEq(t, `{"kata_api_version":1,"extra":42,"issues":[{"short_id":"abc4","new_field":true}],"complete":false}`, out.String())
}
