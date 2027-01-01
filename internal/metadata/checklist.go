package metadata

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"

	"go.kenn.io/kata/internal/uid"
)

// ErrChecklistItemNotFound distinguishes a missing item from invalid input.
var ErrChecklistItemNotFound = errors.New("checklist item not found")

// ChecklistEdit holds one validated operation on an issue's checklist.
type ChecklistEdit struct {
	action, id, text string
}

// NewChecklistEdit validates caller input before either client resolves the issue.
func NewChecklistEdit(action, id, text string) (ChecklistEdit, error) {
	text = strings.TrimSpace(text)
	if (action == "add" || action == "rename") && text == "" {
		return ChecklistEdit{}, errors.New("checklist text must not be blank")
	}
	if action != "add" && !reULID.MatchString(id) {
		return ChecklistEdit{}, errors.New("expected a 26-character checklist item ID in uppercase Crockford base32")
	}
	return ChecklistEdit{action, id, text}, nil
}

// Apply returns the replacement array and the affected item ID.
// Callers must guard the patch with the revision that supplied raw.
func (edit ChecklistEdit) Apply(raw jsontext.Value) (jsontext.Value, string, error) {
	items := []ChecklistItem{}
	var err error
	if raw != nil {
		items, err = ParseChecklist(raw)
		if err != nil {
			return nil, "", err
		}
	}
	id := edit.id
	if edit.action == "add" {
		id, err = uid.New()
		if err != nil {
			return nil, "", err
		}
		items = append(items, ChecklistItem{ID: id, Text: &edit.text, Done: new(false)})
	} else {
		index, err := checklistIndex(items, id)
		if err != nil {
			return nil, "", err
		}
		switch edit.action {
		case "done", "undone", "skip":
			item := &items[index]
			done := edit.action == "done"
			skipped := edit.action == "skip"
			if *item.Done == done && item.IsSkipped() == skipped {
				return raw, id, nil
			}
			item.Done = new(done)
			if skipped {
				item.Skipped = jsontext.Value(`true`)
			} else {
				item.Skipped = nil
			}
		case "rename":
			if *items[index].Text == edit.text {
				return raw, id, nil
			}
			items[index].Text = &edit.text
		case "remove":
			items = slices.Delete(items, index, index+1)
		default:
			return nil, "", fmt.Errorf("unknown checklist action %q", edit.action)
		}
	}
	value, err := json.Marshal(items)
	return value, id, err
}

// ChecklistHasSkip inspects direct item members without imposing current
// write validation on historical event payloads.
func ChecklistHasSkip(raw jsontext.Value) bool {
	_, active := ChecklistSkipState(raw)
	return active
}

// ChecklistSkipState distinguishes a supplied skipped member from a literal
// true. Fresh writes validate supplied members. Historical feature detection
// only needs to know whether any item is actually skipped.
func ChecklistSkipState(raw jsontext.Value) (supplied, active bool) {
	var items []jsontext.Value
	if len(raw) == 0 || json.Unmarshal(raw, &items) != nil {
		return false, false
	}
	for _, rawItem := range items {
		var item struct {
			Skipped jsontext.Value `json:"skipped"`
		}
		if json.Unmarshal(rawItem, &item) != nil || len(item.Skipped) == 0 {
			continue
		}
		supplied = true
		if string(item.Skipped) == "true" {
			return true, true
		}
	}
	return supplied, false
}

func checklistIndex(items []ChecklistItem, id string) (int, error) {
	index := -1
	for i, item := range items {
		if item.ID == id {
			if index != -1 {
				return -1, fmt.Errorf("duplicate checklist item ID %s", id)
			}
			index = i
		}
	}
	if index == -1 {
		return -1, fmt.Errorf("%w: %s", ErrChecklistItemNotFound, id)
	}
	return index, nil
}
