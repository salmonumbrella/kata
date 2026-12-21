package pgstore

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db/dbtest"
)

func BenchmarkFederationLifecycleFold(b *testing.B) {
	if testing.Short() {
		b.Skip("requires postgres testcontainer")
	}
	dsn, cleanup := defaultSchemaTemplate.NewDatabase(b, b.Context())
	b.Cleanup(cleanup)
	store, err := Open(b.Context(), dsn)
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, store.Close()) })
	dbtest.BenchmarkFederationLifecycleFold(b, store, scanFederationFoldEvents, reserveFederationResetTx, federationFoldEvents)
}
