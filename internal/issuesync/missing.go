package issuesync

import (
	"context"

	"go.kenn.io/kata/internal/db"
)

// OpenMissingIssues returns open issues absent from the provider's collection,
// keyed by external ID. The provider validates its IDs when checking visibility.
func OpenMissingIssues(ctx context.Context, store db.Storage, b db.IssueSyncBinding, visible func(string) (bool, error)) (map[string]db.Issue, error) {
	mappings, err := store.ImportMappingsByProjectSource(ctx, b.ProjectID, b.SourceKey)
	if err != nil {
		return nil, err
	}
	externalIDs := map[int64]string{}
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
			externalIDs[*m.IssueID] = m.ExternalID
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
	missing := make(map[string]db.Issue, len(open))
	for _, issue := range open {
		missing[externalIDs[issue.ID]] = issue
	}
	return missing, nil
}
