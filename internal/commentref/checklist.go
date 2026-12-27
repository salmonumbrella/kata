package commentref

import (
	"strings"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/metadata"
)

// ChecklistSelector distinguishes a step reference from a comment handle.
func ChecklistSelector(input string) (string, bool) {
	return strings.CutPrefix(input, "checklist:")
}

// ChecklistVerdicts returns verdicts and their scope records in step order. A copied
// link cannot confer the verdict of another step or another issue.
func ChecklistVerdicts(s metadata.ChecklistSnapshot, issueUID string, records []Record, v db.Verification) ([]db.ChecklistVerdict, []Record) {
	if len(s.Claims) == 0 {
		return nil, nil
	}
	byUID := make(map[string]int)
	for i, r := range records {
		if r.IssueUID == issueUID {
			byUID[r.UID] = i
		}
	}
	counts := make(map[string]int)
	for _, link := range s.Claims {
		counts[link.Comment]++
	}
	itemCounts := make(map[string]int)
	for _, item := range s.Items {
		itemCounts[item.ID]++
	}
	var result []db.ChecklistVerdict
	var claims []Record
	for _, item := range s.Items {
		link := s.Claims[item.ID]
		index, visible := byUID[link.Comment]
		if !visible || counts[link.Comment] != 1 || itemCounts[item.ID] != 1 {
			continue
		}
		handle := verdictHandle(records[index], issueUID)
		claim := v.Claims[handle]
		// A stale imported link can still explain a rename, never a current verdict.
		if !claim.Eligible && link.Text == *item.Text {
			continue
		}
		row := db.ChecklistVerdict{
			ItemID: item.ID, Claim: handle, State: "unconfirmed",
			Confirmations: claim.Confirmations, Refutations: claim.OpenRefutations,
		}
		switch {
		case link.Text != *item.Text:
			row.State = "changed"
			row.Confirmations, row.Refutations = nil, nil
		case len(row.Refutations) > 0:
			row.State = "disputed"
		case len(row.Confirmations) > 0:
			row.State = "confirmed"
		}
		result = append(result, row)
		claims = append(claims, records[index])
	}
	return result, claims
}
