package syncfixture

import (
	"encoding/json/jsontext"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

// AssertLinkOnlyConfigRoundTrip checks that a provider preserves linked mode.
func AssertLinkOnlyConfigRoundTrip[T any](t *testing.T, config T, encode func(T) (jsontext.Value, error), decode func(jsontext.Value) (T, error)) {
	t.Helper()
	raw, err := encode(config)
	require.NoError(t, err)
	linked, err := db.WithLinkOnly(raw)
	require.NoError(t, err)
	decoded, err := decode(linked)
	require.NoError(t, err)
	encoded, err := encode(decoded)
	require.NoError(t, err)
	matches, err := db.IssueSyncConfigMatches(linked, encoded)
	require.NoError(t, err)
	require.True(t, matches)
}
