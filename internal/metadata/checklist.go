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
	if action != "add" {
		if err := ValidateChecklistItemID(id); err != nil {
			return ChecklistEdit{}, err
		}
	}
	return ChecklistEdit{action, id, text}, nil
}

// ValidateChecklistItemID checks the ID syntax shared by edits and comment selectors.
func ValidateChecklistItemID(id string) error {
	if !reULID.MatchString(id) {
		return errors.New("expected a 26-character checklist item ID in uppercase Crockford base32")
	}
	return nil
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
		case "done", "undone":
			items[index].Done = new(edit.action == "done")
		case "rename":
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

// ChecklistClaimPrefix reserves per-item links maintained by comment writes.
const ChecklistClaimPrefix = "checklist.claim."

// ChecklistClaimItemID returns the item ID for a server-maintained claim key.
func ChecklistClaimItemID(key string) (string, bool) {
	id, ok := strings.CutPrefix(key, ChecklistClaimPrefix)
	if !ok || !reULID.MatchString(id) {
		return "", false
	}
	return id, true
}

// ChecklistClaim binds a comment UID to the wording it addressed.
type ChecklistClaim struct {
	Comment string `json:"comment"`
	Text    string `json:"text"`
}

// ChecklistSnapshot holds the steps and their links at one issue revision.
type ChecklistSnapshot struct {
	Items  []ChecklistItem
	Claims map[string]ChecklistClaim
}

// ReadChecklist leaves malformed checklists unannotated. A claim key holding a
// value it cannot read gets a zero link, which is distinct from a missing key.
func ReadChecklist(raw string) ChecklistSnapshot {
	var values map[string]jsontext.Value
	var s ChecklistSnapshot
	if json.Unmarshal([]byte(raw), &values) != nil {
		return s
	}
	s.Items, _ = ParseChecklist(values["checklist"])
	s.Claims = make(map[string]ChecklistClaim)
	for key, value := range values {
		if id, ok := ChecklistClaimItemID(key); ok {
			s.Claims[id] = readChecklistClaim(value)
		}
	}
	return s
}

// storedChecklistClaim tells a missing or null text apart from an empty one.
type storedChecklistClaim struct {
	Comment string  `json:"comment"`
	Text    *string `json:"text"`
}

func readChecklistClaim(value jsontext.Value) ChecklistClaim {
	var link storedChecklistClaim
	if json.Unmarshal(value, &link, json.RejectUnknownMembers(true)) != nil || link.Text == nil || !reULID.MatchString(link.Comment) {
		return ChecklistClaim{}
	}
	return ChecklistClaim{Comment: link.Comment, Text: *link.Text}
}

// Lookup returns the one step with this ID, refusing ambiguous IDs.
func (s ChecklistSnapshot) Lookup(id string) (ChecklistItem, error) {
	i, err := checklistIndex(s.Items, id)
	if err != nil {
		return ChecklistItem{}, err
	}
	return s.Items[i], nil
}
