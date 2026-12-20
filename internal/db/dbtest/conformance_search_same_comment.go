package dbtest

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/pagination"
)

// checkSearchSameComment keeps the document boundary explicit: all terms must
// be in one comment, while issue filters still apply before each page limit.
func checkSearchSameComment(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	otherProject, err := store.CreateProject(ctx, "other-project")
	require.NoError(t, err)

	create := func(projectID int64, title, status string, labels []string, comments ...string) (db.Issue, []db.Comment) {
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: projectID, Title: title, Author: "tester", Labels: labels,
		})
		require.NoError(t, err)
		if status == "closed" {
			_, _, _, err = store.CloseIssue(ctx, issue.ID, "done", "tester", "", nil)
			require.NoError(t, err)
		}
		created := make([]db.Comment, 0, len(comments))
		for _, body := range comments {
			comment, _, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Body: body, Author: "tester"})
			require.NoError(t, err)
			created = append(created, comment)
		}
		return issue, created
	}

	// This issue is created first so applying LIMIT before the same-comment
	// predicate would consume the only result page with a false positive.
	create(project.ID, "release notes", "open", []string{"eligible"}, "canary passed", "rollback staging")
	create(project.ID, "title canary", "open", []string{"eligible"}, "rollback staging")
	first, firstComments := create(project.ID, "canary deploy log one", "open", []string{"eligible"}, "rollback approved for canary", "canary rollback confirmed")
	second, _ := create(project.ID, "deploy log two", "open", []string{"eligible"}, "canary rollback confirmed")
	create(project.ID, "closed deploy", "closed", []string{"eligible"}, "canary rollback closed")
	create(project.ID, "blocked deploy", "open", []string{"eligible", "blocked"}, "canary rollback blocked")
	create(project.ID, "unlabeled deploy", "open", nil, "canary rollback unlabeled")
	create(otherProject.ID, "other project deploy", "open", []string{"eligible"}, "canary rollback elsewhere")

	params := db.SearchFTSParams{
		ProjectID: project.ID, Query: "canary rollback", Limit: 1, StableOrder: true,
		SameComment: true, Status: "open", Labels: []string{"ELIGIBLE"}, ExcludeLabels: []string{"BLOCKED"},
	}
	onlyProject := db.WithAuthorizedProjects(ctx, []string{project.UID})
	page, err := store.SearchFTS(onlyProject, params)
	require.NoError(t, err)
	require.Len(t, page, 1)
	assert.Equal(t, first.ID, page[0].Issue.ID)
	assert.Equal(t, []string{"comments"}, page[0].MatchedIn)

	params.After = &pagination.Position{CreatedAt: page[0].Issue.CreatedAt, ID: page[0].Issue.ID}
	page, err = store.SearchFTS(onlyProject, params)
	require.NoError(t, err)
	require.Len(t, page, 1)
	assert.Equal(t, second.ID, page[0].Issue.ID)

	// The cursor after the last matching issue must be exhausted, rather than
	// returning a duplicate issue from another qualifying comment.
	params.After = &pagination.Position{CreatedAt: page[0].Issue.CreatedAt, ID: page[0].Issue.ID}
	page, err = store.SearchFTS(onlyProject, params)
	require.NoError(t, err)
	assert.Empty(t, page)

	// An allowlist containing only the second issue must still admit that hit;
	// this catches accidental use of the first page's issue as the scope.
	params.AllowedIssueIDs = []int64{second.ID}
	params.After = nil
	page, err = store.SearchFTS(onlyProject, params)
	require.NoError(t, err)
	require.Len(t, page, 1)
	assert.Equal(t, second.ID, page[0].Issue.ID)

	// Editing one qualifying comment keeps the issue visible; editing the last
	// one removes it. This also exercises both backends' comment reindex path.
	params.AllowedIssueIDs = []int64{first.ID}
	_, _, _, err = store.EditComment(ctx, db.EditCommentParams{
		IssueID: first.ID, CommentUID: firstComments[0].UID, Actor: "tester", Body: "canary only",
	})
	require.NoError(t, err)
	params.After = nil
	page, err = store.SearchFTS(onlyProject, params)
	require.NoError(t, err)
	require.Len(t, page, 1)
	assert.Equal(t, first.ID, page[0].Issue.ID)

	_, _, _, err = store.EditComment(ctx, db.EditCommentParams{
		IssueID: first.ID, CommentUID: firstComments[1].UID, Actor: "tester", Body: "rollback only",
	})
	require.NoError(t, err)
	page, err = store.SearchFTS(onlyProject, params)
	require.NoError(t, err)
	assert.Empty(t, page)
	return nil
}
