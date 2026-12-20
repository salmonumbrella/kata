package transcript

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInvocationMarker(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	v := Invocation{Agent: "codex", SessionID: "00000000-0000-4000-8000-000000000001", WrittenAt: "2026-01-02T03:04:05.000Z", CallID: "call-1"}
	encoded, err := FormatInvocation(v, now)
	require.NoError(t, err)
	got, err := ParseInvocation(encoded, now)
	require.NoError(t, err)
	assert.Equal(t, v, got)
	assert.Equal(t, "agent=codex; session=00000000-0000-4000-8000-000000000001; at=2026-01-02T03:04:05.000Z; call=call-1", encoded)
	_, err = ParseInvocation(strings.Replace(encoded, ".000Z", "Z", 1), now)
	require.NoError(t, err)
	for _, bad := range []string{
		strings.Repeat("x", MaxInvocationHeaderBytes+1),
		strings.Replace(encoded, "agent=codex", "agent=codex; agent=pi", 1),
		strings.Replace(encoded, "call=call-1", "unknown=call-1", 1),
		strings.Replace(encoded, "; session=", ";session=", 1),
		encoded + "\r\nInjected: yes",
		strings.Replace(encoded, "03:04:05", "02:04:05", 1),
		strings.Replace(encoded, "call-1", "bad/path", 1),
		encoded + "; call=other",
	} {
		_, err := ParseInvocation(bad, now)
		assert.Error(t, err)
	}
}
