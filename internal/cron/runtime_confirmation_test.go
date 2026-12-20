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
		"epoch":                 func(c *RuntimeConfirmation) { c.Epoch = strings.ToLower(id) },
		"generation":            func(c *RuntimeConfirmation) { c.Generation = "old" },
		"adapter":               func(c *RuntimeConfirmation) { c.Adapter = "not/portable" },
		"active":                func(c *RuntimeConfirmation) { c.Active = false },
		"selections[1].job_uid": func(c *RuntimeConfirmation) { c.Selections = []RuntimeSelection{s, s} },
		"selections[0].workflow_definition_event_uid": func(c *RuntimeConfirmation) { c.Selections[0].WorkflowUID = id },
		"selections[0].workflow_uid":                  func(c *RuntimeConfirmation) { c.Selections[0].WorkflowDefinitionEventUID = id },
		"selections[0].job_uid":                       func(c *RuntimeConfirmation) { c.Selections[0].JobUID = strings.ToLower(id) },
		"selections[0].definition_event_uid":          func(c *RuntimeConfirmation) { c.Selections[0].DefinitionEventUID = "" },
	} {
		t.Run(name, func(t *testing.T) {
			c := valid
			c.Selections = []RuntimeSelection{s}
			change(&c)
			err := c.Validate()
			require.ErrorIs(t, err, ErrInvalid)
			require.ErrorContains(t, err, name)
		})
	}
}
