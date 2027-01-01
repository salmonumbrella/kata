package issuesync

import (
	"context"
	"fmt"

	"go.kenn.io/kata/internal/db"
)

// MissingIssue pairs an open issue with its absent source object.
type MissingIssue struct {
	Mapping db.ImportMapping
	Issue   db.Issue
}

// OpenMissingIssues returns open issues absent from the provider's collection,
// keyed by external ID. The provider validates its IDs when checking visibility.
func OpenMissingIssues(ctx context.Context, store db.Storage, b db.IssueSyncBinding, visible func(string) (bool, error)) (map[string]MissingIssue, error) {
	mappings, err := store.ImportMappingsByProjectSource(ctx, b.ProjectID, b.SourceKey)
	if err != nil {
		return nil, err
	}
	byIssue := map[int64]db.ImportMapping{}
	var ids []int64
	for _, m := range mappings {
		if m.ObjectType != "issue" || m.IssueID == nil {
			continue
		}
		found, err := visible(m.ExternalID)
		if err != nil {
			return nil, err
		}
		if !found {
			byIssue[*m.IssueID] = m
			ids = append(ids, *m.IssueID)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	open, err := store.ListIssues(ctx, db.ListIssuesParams{ProjectID: b.ProjectID, Status: "open", AllowedIssueIDs: ids})
	if err != nil {
		return nil, err
	}
	missing := make(map[string]MissingIssue, len(open))
	for _, issue := range open {
		m, ok := byIssue[issue.ID]
		if !ok {
			return nil, fmt.Errorf("open issue has no source mapping")
		}
		missing[m.ExternalID] = MissingIssue{Mapping: m, Issue: issue}
	}
	return missing, nil
}
