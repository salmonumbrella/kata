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
		{"add", "blank", []string{"  "}},
		{"add", "blank", []string{"First", "  "}},
		{"done", "uppercase Crockford", []string{"01arz3ndektsv4rrffq69g5fav"}},
		{"done", "uppercase Crockford", []string{"01ARZ3NDEKTSV4RRFFQ69G5FAV", "bad"}},
	} {
		args := []string{"--project", "example-project", "checklist", tc.action, "abc4"}
		_, _, err := d.Run(append(args, tc.values...)...)
		assert.Equal(t, cli.KindValidation, clitest.RequireCLIError(t, err, cli.ExitValidation).Kind)
		assert.ErrorContains(t, err, tc.message)
	}
	assert.Empty(t, d.Requests("POST", "/api/v1/projects/resolve"))
}
