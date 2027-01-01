package issuecmd

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
)

func TestChecklistSkipRequiresDaemonAPI(t *testing.T) {
	const id = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	const raw = `[{"id":"` + id + `","text":"Review","done":false,"skipped":true}]`
	for _, version := range []string{"0.160.0", "", "unknown"} {
		for _, args := range [][]string{
			{"checklist", "skip", "abc4", id},
			{"meta", "set", "abc4", "checklist", raw, "--json-value"},
		} {
			t.Run(version+"/"+args[0], func(t *testing.T) {
				d := newBoundFakeDaemon(t, withAPIVersion(version))
				_, _, err := d.Run(args...)
				got := clitest.RequireCLIError(t, err, cli.ExitValidation)
				assert.Equal(t, "daemon_api_too_old", got.Code)
				assert.Empty(t, d.Requests("POST", fakeIssuePathIn(fakeProjectID, "abc4")+"/metadata"))
			})
		}
	}
}

func TestChecklistValidatesBeforeLookup(t *testing.T) {
	d := clitest.NewFakeDaemon(t)
	for _, tc := range []struct{ action, value, message string }{
		{"add", "  ", "blank"},
		{"done", "01arz3ndektsv4rrffq69g5fav", "uppercase Crockford"},
	} {
		_, _, err := d.Run("--project", "example-project", "checklist", tc.action, "abc4", tc.value)
		assert.Equal(t, cli.KindValidation, clitest.RequireCLIError(t, err, cli.ExitValidation).Kind)
		assert.ErrorContains(t, err, tc.message)
	}
	assert.Empty(t, d.Requests("POST", "/api/v1/projects/resolve"))
}
