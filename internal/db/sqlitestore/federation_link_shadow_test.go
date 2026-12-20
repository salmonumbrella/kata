package sqlitestore

import (
	"testing"

	"go.kenn.io/kata/internal/db/dbtest"
)

func TestFederationLinkShadow(t *testing.T) {
	store, project, _ := incrementalTestStore(t)
	dbtest.CheckFederationLinkShadow(t, store, project)
}
