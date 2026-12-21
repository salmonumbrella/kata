package sqlitestore

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db/dbtest"
)

func BenchmarkFederationLifecycleFold(b *testing.B) {
	store, err := Open(b.Context(), filepath.Join(b.TempDir(), "lifecycle.db"))
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, store.Close()) })
	dbtest.BenchmarkFederationLifecycleFold(b, store, scanFederationFoldEvents, reserveFederationResetTx, federationFoldEvents)
}
