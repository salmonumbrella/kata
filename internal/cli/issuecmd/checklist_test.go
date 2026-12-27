package issuecmd

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
)

func TestChecklistValidatesBeforeLookup(t *testing.T) {
	d := clitest.NewFakeDaemon(t)
	for _, tc := range []struct {
		action, message string
		values          []string
	}{
		{"add", "checklist text must not be blank", []string{"  "}},
		{"add", "item 2: checklist text must not be blank", []string{"First", "  "}},
		{"done", "expected a 26-character checklist item ID in uppercase Crockford base32", []string{"01arz3ndektsv4rrffq69g5fav"}},
		{"done", "item 2: expected a 26-character checklist item ID in uppercase Crockford base32", []string{"01ARZ3NDEKTSV4RRFFQ69G5FAV", "bad"}},
	} {
		args := []string{"--project", "example-project", "checklist", tc.action, "abc4"}
		_, _, err := d.Run(append(args, tc.values...)...)
		assert.Equal(t, cli.KindValidation, clitest.RequireCLIError(t, err, cli.ExitValidation).Kind)
		assert.EqualError(t, err, tc.message)
	}
	assert.Empty(t, d.Requests("POST", "/api/v1/projects/resolve"))
}
