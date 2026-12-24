package pgstore_test

import (
	"testing"

	"go.kenn.io/kata/internal/db/dbtest"
)

func TestFederationDifferential(t *testing.T) {
	store, _ := openConformanceStore(t)
	t.Cleanup(func() { _ = store.Close() })
	dbtest.RunFederationDifferential(t, store)
}
