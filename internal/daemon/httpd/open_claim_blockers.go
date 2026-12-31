package httpd

import (
	"context"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
)

// OpenClaimBlockers reports readable active blockers after an explicit
// claim commits. An unavailable advisory read leaves the claim intact.
func OpenClaimBlockers(ctx context.Context, store db.Storage, issue db.Issue) []api.IssueRef {
	if issue.Status != "open" {
		return nil
	}

	blockers, err := store.OpenBlockers(
		db.WithoutIssueRegistries(ctx), issue.ID, IssueScopeFromContext(ctx),
	)
	if err != nil || len(blockers) == 0 {
		return nil
	}

	type projectKey struct {
		id  int64
		uid string
	}
	readable := make(map[projectKey]bool)
	var refs []api.IssueRef
	var exposed []int64
	for _, b := range blockers {
		key := projectKey{b.ProjectID, b.ProjectUID}
		allowed, checked := readable[key]
		if !checked {
			allowed, err = notificationProjectReadable(ctx, b.ProjectID, b.ProjectUID)
			if err != nil {
				return nil
			}
			readable[key] = allowed
		}
		if !allowed {
			continue
		}
		refs = append(refs, api.IssueRef{
			UID:         b.UID,
			ShortID:     b.ShortID,
			QualifiedID: QualifiedID(b.ProjectName, b.ShortID),
			Title:       b.Title,
			Status:      b.Status,
		})
		exposed = append(exposed, b.ID)
	}

	for _, id := range exposed {
		db.RecordIssueScopeTarget(ctx, id)
		db.RecordExposedIssue(ctx, id)
	}
	return refs
}
