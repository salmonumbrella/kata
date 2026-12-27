package commentref

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/metadata"
)

func TestChecklistVerdicts(t *testing.T) {
	const id = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	const other = "01ARZ3NDEKTSV4RRFFQ69G5FAW"
	now := time.Now()
	claim := makeVerdictRecord("01ARZ3NDEKTSV4RRFFQ69G5001", "issue", "worker", "", "", "", "result", now, nil)
	check := makeVerdictRecord("01ARZ3NDEKTSV4RRFFQ69G5002", "issue", "peer", "", claim.UID, "confirm", confirmationBody, now, nil)
	self, short, objection, replacement := check, check, check, check
	self.Author = claim.Author
	short.Body = "short"
	objection.UID, objection.Handle, objection.ReplyKind = "01ARZ3NDEKTSV4RRFFQ69G5003", "c:9g5003", "refute"
	replacement.ReplyKind = "supersede"
	edited := claim
	edited.EditedAt = &now
	link := metadata.ChecklistClaim{Comment: claim.UID, Text: "Retry"}
	for _, tc := range []struct {
		name, state string
		records     []Record
	}{
		{"alone", "unconfirmed", []Record{claim}},
		{"self", "unconfirmed", []Record{claim, self}},
		{"shortened", "unconfirmed", []Record{claim, short}},
		{"edited", "unconfirmed", []Record{edited, check}},
		{"independent", "confirmed", []Record{claim, check}},
		{"open dispute", "disputed", []Record{claim, check, objection}},
		{"superseded", "", []Record{claim, replacement}},
		{"hidden", "", []Record{check}},
		{"changed", "changed", []Record{claim, check}},
		{"changed superseded", "changed", []Record{claim, replacement}},
		{"duplicate", "", []Record{claim, check}},
		{"copied", "", []Record{claim, check}},
		{"other issue", "", []Record{claim, check}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			item := metadata.ChecklistItem{ID: id, Text: new("Retry"), Done: new(true)}
			s := metadata.ChecklistSnapshot{Items: []metadata.ChecklistItem{item}, Claims: map[string]metadata.ChecklistClaim{id: link}}
			issue := "issue"
			switch tc.name {
			case "duplicate":
				s.Items = append(s.Items, item)
			case "copied":
				item.ID = other
				s.Items = append(s.Items, item)
				s.Claims[other] = link
			case "other issue":
				issue = "other"
			case "changed", "changed superseded":
				*item.Text = "Different"
			}
			rows, claims := ChecklistVerdicts(s, issue, tc.records, Evaluate(tc.records, issue))
			if tc.state == "" {
				assert.Empty(t, claims)
				assert.Empty(t, rows)
				return
			}
			require.Len(t, rows, 1)
			require.Len(t, claims, 1)
			assert.Equal(t, claim.UID, claims[0].UID)
			assert.Equal(t, tc.state, rows[0].State)
			assert.Equal(t, claim.Handle, rows[0].Claim)
			if tc.state == "disputed" {
				assert.Equal(t, []string{check.Handle}, rows[0].Confirmations)
				assert.Equal(t, []string{objection.Handle}, rows[0].Refutations)
			}
		})
	}
}
