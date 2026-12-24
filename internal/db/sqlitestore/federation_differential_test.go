package sqlitestore_test

import (
	"testing"

	"go.kenn.io/kata/internal/db/dbtest"
)

func TestFederationDifferential(t *testing.T) {
	dbtest.RunFederationDifferential(t, openTestDB(t))
}
