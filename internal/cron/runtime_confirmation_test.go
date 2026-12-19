package cron

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRuntimeConfirmationValidation(t *testing.T) {
	const id = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	s := RuntimeSelection{JobUID: id, DefinitionEventUID: id}
	valid := RuntimeConfirmation{Epoch: id, Generation: id, Sequence: 1, Active: true, Adapter: "example", IntervalSeconds: 10, Selections: []RuntimeSelection{s}}
	require.NoError(t, valid.Validate())
	for name, change := range map[string]func(*RuntimeConfirmation){
		"epoch":                     func(c *RuntimeConfirmation) { c.Epoch = strings.ToLower(id) },
		"generation":                func(c *RuntimeConfirmation) { c.Generation = "old" },
		"sequence":                  func(c *RuntimeConfirmation) { c.Sequence = 0 },
		"adapter":                   func(c *RuntimeConfirmation) { c.Adapter = "not/portable" },
		"interval":                  func(c *RuntimeConfirmation) { c.IntervalSeconds = 9 },
		"inactive":                  func(c *RuntimeConfirmation) { c.Active = false },
		"duplicate":                 func(c *RuntimeConfirmation) { c.Selections = []RuntimeSelection{s, s} },
		"too many":                  func(c *RuntimeConfirmation) { c.Selections = make([]RuntimeSelection, 129) },
		"missing workflow revision": func(c *RuntimeConfirmation) { c.Selections[0].WorkflowUID = id },
		"extra workflow revision":   func(c *RuntimeConfirmation) { c.Selections[0].WorkflowDefinitionEventUID = id },
		"lowercase job":             func(c *RuntimeConfirmation) { c.Selections[0].JobUID = strings.ToLower(id) },
		"missing revision":          func(c *RuntimeConfirmation) { c.Selections[0].DefinitionEventUID = "" },
	} {
		t.Run(name, func(t *testing.T) {
			c := valid
			c.Selections = []RuntimeSelection{s}
			change(&c)
			require.ErrorIs(t, c.Validate(), ErrInvalid)
		})
	}
}
