package pgstore

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db/dbtest"
)

func TestFederationLinkShadow(t *testing.T) {
	store := openScopedPGStore(t)
	p, err := store.CreateProject(t.Context(), "shadow-project")
	require.NoError(t, err)
	_, err = store.EnableProjectFederation(t.Context(), p.ID, "worker")
	require.NoError(t, err)
	dbtest.CheckFederationLinkShadow(t, store, p)
}
