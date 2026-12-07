package commentref

import (
	"cmp"
	"fmt"
	"slices"

	"go.kenn.io/kata/internal/db"
)

// Findings selector values.
const (
	FindingsOpen = "open"
	FindingsAll  = "all"
)

// Finding statuses annotated on review findings.
const (
	FindingStatusOpen     = "open"
	FindingStatusResolved = "resolved"
)

// resolvedFindings collects the UIDs that a resolving reply targets. A reply
// that a refute targets no longer resolves; a new reply to the finding does.
// Callers pass a graph holding every visible reply to the findings they show.
func resolvedFindings(records []Record) map[string]bool {
	refuted := map[string]bool{}
	for _, r := range records {
		if r.ReplyToUID != "" && r.ReplyKind == "refute" {
			refuted[r.ReplyToUID] = true
		}
	}
	resolved := map[string]bool{}
	for _, r := range records {
		if r.ReplyToUID != "" && !refuted[r.UID] && db.ResolvesFinding(r.ReplyKind, r.FindingDisposition) {
			resolved[r.ReplyToUID] = true
		}
	}
	return resolved
}

func findingStatus(r Record, resolved map[string]bool) string {
	switch {
	case r.FindingSeverity == "":
		return ""
	case resolved[r.UID]:
		return FindingStatusResolved
	default:
		return FindingStatusOpen
	}
}

// OpenFindings returns the UIDs of issueUID's unresolved findings with the
// given severity, oldest first.
func OpenFindings(records []Record, issueUID, severity string) []string {
	resolved := resolvedFindings(records)
	var open []Record
	for _, r := range records {
		if r.IssueUID == issueUID && r.FindingSeverity == severity && !resolved[r.UID] {
			open = append(open, r)
		}
	}
	slices.SortFunc(open, compareRecords)
	uids := make([]string, len(open))
	for i, r := range open {
		uids[i] = r.UID
	}
	return uids
}

// selectFindings lists issueUID's findings, most severe first, keeping only
// unresolved ones for the open view.
func selectFindings(records []Record, issueUID string, opts Options) (Selection, error) {
	if opts.Findings != FindingsOpen && opts.Findings != FindingsAll {
		return Selection{}, fmt.Errorf("invalid findings view %q; use open or all", opts.Findings)
	}
	if opts.Thread != "" || opts.Inbound != "" || opts.Kind != "" || opts.Since != "" {
		return Selection{}, fmt.Errorf("findings cannot be combined with thread, inbound, kind, or since")
	}
	resolved := resolvedFindings(records)
	result := Selection{Comments: []Record{}}
	for _, r := range records {
		if r.IssueUID != issueUID || r.FindingSeverity == "" {
			continue
		}
		r.FindingStatus = findingStatus(r, resolved)
		if opts.Findings == FindingsOpen && r.FindingStatus != FindingStatusOpen {
			continue
		}
		result.Comments = append(result.Comments, localHandles(r, issueUID))
	}
	slices.SortFunc(result.Comments, func(a, b Record) int {
		return cmp.Or(cmp.Compare(db.FindingSeverityRank(a.FindingSeverity), db.FindingSeverityRank(b.FindingSeverity)), compareRecords(a, b))
	})
	return result, nil
}
