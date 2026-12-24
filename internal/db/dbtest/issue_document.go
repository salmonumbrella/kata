package dbtest

import (
	"encoding/json/jsontext"
	"testing"

	"go.kenn.io/kata/internal/db/dbtest/federationtest"
)

// IssueDocument fills missing fields in creation and snapshot fixtures.
func IssueDocument(t testing.TB, issueUID string, payload jsontext.Value) jsontext.Value {
	t.Helper()
	return federationtest.IssueDocument(t, issueUID, payload)
}
