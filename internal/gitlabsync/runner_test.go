package gitlabsync

import (
	"context"
	"encoding/json/v2"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest/syncfixture"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/issuesync"
)

type runnerHarness struct {
	t        *testing.T
	fake     *fakeGitLab
	store    *sqlitestore.Store
	project  db.Project
	binding  db.IssueSyncBinding
	runner   *issuesync.Runner
	now      time.Time
	warnings []string
}

func newRunnerHarness(t *testing.T, prefix bool, mode string) *runnerHarness {
	t.Helper()
	t.Setenv("KATA_HOME", t.TempDir())
	ctx := t.Context()
	store, err := sqlitestore.Open(ctx, filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	project, err := store.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	h := &runnerHarness{t: t, fake: newFakeGitLab(t), store: store, project: project, now: time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)}
	h.fake.now = func() time.Time { return h.now }
	h.bind(h.fake.config(prefix, mode), nil)
	h.runner = NewRunner(RunnerConfig{Store: store, Fetcher: h.fake.fetcher(t), Clock: func() time.Time { return h.now }, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	return h
}

func (h *runnerHarness) bind(cfg Config, expected *db.IssueSyncBindingPrecondition) {
	h.t.Helper()
	raw, err := EncodeConfig(cfg)
	require.NoError(h.t, err)
	b, err := h.store.UpsertIssueSyncBinding(h.t.Context(), db.UpsertIssueSyncBindingParams{
		ProjectID: h.project.ID, Provider: Provider, SourceKey: cfg.SourceKey(), RemoteID: cfg.RemoteID(),
		DisplayName: cfg.DisplayName(), Config: raw, IntervalSeconds: 300, ExpectedBinding: expected,
	})
	require.NoError(h.t, err)
	h.binding = b
}

func (h *runnerHarness) rebind(mutate func(*Config)) {
	h.t.Helper()
	current, err := syncfixture.SingleIssueSyncBinding(h.t.Context(), h.store, h.project.ID)
	require.NoError(h.t, err)
	cfg, err := DecodeConfig(current.Config)
	require.NoError(h.t, err)
	mutate(&cfg)
	h.bind(cfg, &db.IssueSyncBindingPrecondition{ID: current.ID, Config: current.Config, IntervalSeconds: current.IntervalSeconds})
}

func (h *runnerHarness) run() (issuesync.RunResult, error) {
	h.now = h.now.Add(10 * time.Minute)
	result, err := h.runner.RunOnce(h.t.Context(), h.binding.ID)
	if err != nil && issuesync.IsBlockedStatusWarning(err) {
		// The daemon reports blocked status items as warnings on a successful run.
		h.warnings = append(h.warnings, err.Error())
		return result, nil
	}
	return result, err
}

func (h *runnerHarness) issue(iid int) db.Issue {
	h.t.Helper()
	m, err := h.store.ImportMappingBySource(h.t.Context(), h.project.ID, h.binding.SourceKey, "issue", IssueExternalID(int64(900000+iid)))
	require.NoError(h.t, err)
	issue, err := h.store.IssueByID(h.t.Context(), *m.IssueID)
	require.NoError(h.t, err)
	return issue
}

func (h *runnerHarness) count() int {
	h.t.Helper()
	issues, err := h.store.ListIssues(h.t.Context(), db.ListIssuesParams{ProjectID: h.project.ID})
	require.NoError(h.t, err)
	return len(issues)
}

func (h *runnerHarness) cursor() *time.Time {
	h.t.Helper()
	b, err := syncfixture.SingleIssueSyncBinding(h.t.Context(), h.store, h.project.ID)
	require.NoError(h.t, err)
	return b.LastCursorAt
}

func (h *runnerHarness) seed() {
	upstream := h.now.Add(-time.Hour)
	h.fake.addIssue(1, "Parent issue", "opened", upstream)
	h.fake.addIssue(2, "Child task", "opened", upstream.Add(time.Minute)).IssueType = "task"
	h.fake.addIssue(3, "Shipped", "closed", upstream.Add(2*time.Minute))
	h.fake.addIssue(4, "Epic child", "opened", upstream.Add(3*time.Minute))
	h.fake.addIssue(5, "Quiet", "opened", upstream.Add(4*time.Minute))
	h.fake.parents[2] = "gid://gitlab/WorkItem/900001"
	h.fake.parents[4] = "gid://gitlab/WorkItem/12"
	h.fake.external[4] = true
	h.fake.notes[1] = []Note{
		{ID: 71, Body: "first user note", Author: &User{Username: "example-commenter"}, CreatedAt: new(upstream)},
		{ID: 72, Body: "added label", System: true, CreatedAt: new(upstream)},
		{ID: 73, Body: "internal only", Internal: true, CreatedAt: new(upstream)},
		{ID: 74, Body: "second user note", CreatedAt: new(upstream.Add(time.Second))},
	}
	h.fake.update(1, func(i *Issue) { i.UserNotesCount = 3 })
}

func TestInitialSyncImportsIssuesNotesParentsAndAdvancesCursor(t *testing.T) {
	h := newRunnerHarness(t, true, "")
	h.seed()
	result, err := h.run()
	require.NoError(t, err)
	assert.Equal(t, 5, result.Import.Created)
	assert.Equal(t, 2, result.Import.Comments, "system and internal notes stay out")
	require.NotNil(t, h.cursor())
	assert.Equal(t, h.now, *h.cursor())

	parent, child, closed := h.issue(1), h.issue(2), h.issue(3)
	assert.Equal(t, "[GitLab #1] Parent issue", parent.Title)
	assert.Equal(t, "Body of Parent issue\n---\nImported from GitLab: https://gitlab.example/example-group/sub-group/example-project/-/issues/1", parent.Body)
	assert.Equal(t, "example-author", parent.Author)
	require.NotNil(t, parent.Owner)
	assert.Equal(t, "example-owner", *parent.Owner, "first assignee only")
	assert.Equal(t, "closed", closed.Status)
	require.NotNil(t, closed.ClosedReason)
	assert.Equal(t, "done", *closed.ClosedReason)
	labels, err := h.store.LabelsByIssue(t.Context(), parent.ID)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"bug", "priority::high"}, labelNames(labels))
	links, err := h.store.LinksByIssue(t.Context(), child.ID)
	require.NoError(t, err)
	require.Len(t, links, 1)
	assert.Equal(t, "parent", links[0].Type)
	assert.Equal(t, parent.ID, links[0].ToIssueID)
	epicChildLinks, err := h.store.LinksByIssue(t.Context(), h.issue(4).ID)
	require.NoError(t, err)
	assert.Empty(t, epicChildLinks, "an epic parent outside the project is not imported")
	comments, err := h.store.CommentsByIssue(t.Context(), parent.ID)
	require.NoError(t, err)
	require.Len(t, comments, 2)
	assert.Equal(t, "first user note", comments[0].Body)
	assert.Equal(t, "example-commenter", comments[0].Author)
	assert.Equal(t, "gitlab-ghost", comments[1].Author)
}

func TestRepeatedSyncIsUnchangedAndUsesCursorOverlap(t *testing.T) {
	h := newRunnerHarness(t, true, "")
	h.seed()
	_, err := h.run()
	require.NoError(t, err)
	firstCursor := *h.cursor()
	result, err := h.run()
	require.NoError(t, err)
	assert.Zero(t, result.Import.Created+result.Import.Updated+result.Import.Comments)
	assert.Equal(t, 5, h.count())
	reqs := h.fake.requestsTo(http.MethodGet, "/api/v4/projects/4242/issues")
	last := reqs[len(reqs)-1]
	assert.Equal(t, firstCursor.Add(-2*time.Minute).Format(time.RFC3339), last.Query.Get("updated_after"))

	// Upstream edits and a new note replay idempotently.
	h.fake.update(5, func(i *Issue) {
		i.Title = "Quiet renamed"
		i.UpdatedAt = new(h.now.Add(time.Minute))
		i.UserNotesCount = 1
	})
	h.fake.notes[5] = []Note{{ID: 91, Body: "late note", CreatedAt: new(h.now)}}
	result, err = h.run()
	require.NoError(t, err)
	assert.Equal(t, 1, result.Import.Updated)
	assert.Equal(t, 1, result.Import.Comments)
	assert.Equal(t, "[GitLab #5] Quiet renamed", h.issue(5).Title)
	h.fake.update(5, func(i *Issue) { i.UpdatedAt = new(h.now.Add(time.Minute)) })
	_, err = h.run()
	require.NoError(t, err)
	comments, err := h.store.CommentsByIssue(t.Context(), h.issue(5).ID)
	require.NoError(t, err)
	assert.Len(t, comments, 1, "a re-read note is not duplicated")
	assert.Equal(t, 5, h.count())
}

func TestPartialFailureKeepsCursorAndRecoversWithoutDuplicates(t *testing.T) {
	h := newRunnerHarness(t, true, "")
	h.seed()
	h.fake.fail(http.MethodGet, "/api/v4/projects/4242/issues/1/notes", 500, 500, 500, 500)
	_, err := h.run()
	require.ErrorContains(t, err, "HTTP 500")
	assert.Nil(t, h.cursor(), "a failed run never advances the cursor")
	status, err := syncfixture.SingleIssueSyncStatus(t.Context(), h.store, h.project.ID)
	require.NoError(t, err)
	assert.Contains(t, status.LastError, "HTTP 500")
	assert.NotContains(t, status.LastError, fakeToken)
	assert.Zero(t, h.count(), "preparation failed before any import")

	result, err := h.run()
	require.NoError(t, err)
	assert.Equal(t, 5, result.Import.Created)
	_, err = h.run()
	require.NoError(t, err)
	assert.Equal(t, 5, h.count())
}

func TestLastErrorNeverPersistsUnprefixedCredential(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	project, err := store.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	fake := newFakeGitLab(t)
	fake.token = syntheticOAuthToken
	cfg := fake.config(true, "")
	raw, err := EncodeConfig(cfg)
	require.NoError(t, err)
	b, err := store.UpsertIssueSyncBinding(t.Context(), db.UpsertIssueSyncBindingParams{ProjectID: project.ID, Provider: Provider, SourceKey: cfg.SourceKey(), RemoteID: cfg.RemoteID(), DisplayName: cfg.DisplayName(), Config: raw, IntervalSeconds: 300, ExpectedBinding: &db.IssueSyncBindingPrecondition{}})
	require.NoError(t, err)
	fake.fail(http.MethodGet, "/api/v4/projects/4242", http.StatusUnauthorized)
	runner := NewRunner(RunnerConfig{Store: store, Fetcher: fake.fetcher(t), Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	_, err = runner.RunOnce(t.Context(), b.ID)
	require.ErrorContains(t, err, "HTTP 401")
	assert.NotContains(t, err.Error(), syntheticOAuthToken)
	status, err := syncfixture.SingleIssueSyncStatus(t.Context(), store, project.ID)
	require.NoError(t, err)
	assert.Contains(t, status.LastError, "HTTP 401")
	assert.NotContains(t, status.LastError, syntheticOAuthToken, "persisted LastError")
}

func TestSourceIdentityMismatchFailsClosed(t *testing.T) {
	h := newRunnerHarness(t, true, "")
	h.seed()
	// The bound route answers HTTP 200 with another project's identity.
	h.fake.answerProjectID = 999
	_, err := h.run()
	require.ErrorContains(t, err, "GitLab project identity mismatch")
	assert.Zero(t, h.count())
	assert.NotEmpty(t, h.fake.requestsTo(http.MethodGet, "/api/v4/projects/4242"), "the request stayed on the bound route")
	assert.Empty(t, h.fake.requestsTo(http.MethodGet, "/api/v4/projects/4242/issues"), "nothing is listed from the wrong project")
	assert.Nil(t, h.cursor())

	h2 := newRunnerHarness(t, true, "")
	raw, err := EncodeConfig(h2.fake.config(true, ""))
	require.NoError(t, err)
	_, err = h2.store.UpsertIssueSyncBinding(t.Context(), db.UpsertIssueSyncBindingParams{
		ProjectID: h2.project.ID, Provider: Provider, SourceKey: "gitlab:" + h2.fake.host + ":1", RemoteID: "1", DisplayName: "x/y", Config: raw, IntervalSeconds: 300,
		ExpectedBinding: &db.IssueSyncBindingPrecondition{ID: h2.binding.ID, Config: h2.binding.Config, IntervalSeconds: h2.binding.IntervalSeconds},
	})
	require.Error(t, err, "storage refuses to switch an existing binding to another source")
}

func TestProjectRenameRefreshesPathAndKeepsIdentity(t *testing.T) {
	h := newRunnerHarness(t, true, "")
	h.seed()
	_, err := h.run()
	require.NoError(t, err)
	h.fake.project.PathWithNamespace = "example-group/renamed-project"
	h.fake.update(2, func(i *Issue) { i.UpdatedAt = new(h.now.Add(time.Minute)) })
	result, err := h.run()
	require.NoError(t, err)
	assert.Equal(t, "example-group/renamed-project", result.Binding.DisplayName)
	cfg, err := DecodeConfig(result.Binding.Config)
	require.NoError(t, err)
	assert.Equal(t, "example-group/renamed-project", cfg.ProjectPath)
	assert.Equal(t, h.binding.SourceKey, result.Binding.SourceKey)
	assert.Equal(t, 5, h.count())
}

func TestSinceCutoffAndTitlePrefixOff(t *testing.T) {
	h := newRunnerHarness(t, false, "")
	h.seed()
	h.rebind(func(c *Config) { c.Since = h.now.Add(-time.Hour + 90*time.Second).Format(time.RFC3339) })
	result, err := h.run()
	require.NoError(t, err)
	assert.Equal(t, 3, result.Import.Created, "only issues updated after the cutoff")
	issue := h.issue(3)
	assert.Equal(t, "Shipped", issue.Title)
	labels, err := h.store.LabelsByIssue(t.Context(), issue.ID)
	require.NoError(t, err)
	assert.Contains(t, labelNames(labels), "gitlab")
}

func TestUnsupportedHierarchyPreservesParentLinks(t *testing.T) {
	h := newRunnerHarness(t, true, "")
	h.seed()
	_, err := h.run()
	require.NoError(t, err)
	h.fake.noHierarchy = true
	h.fake.parents[2] = ""
	h.fake.update(2, func(i *Issue) { i.UpdatedAt = new(h.now.Add(time.Minute)) })
	_, err = h.run()
	require.NoError(t, err)
	links, err := h.store.LinksByIssue(t.Context(), h.issue(2).ID)
	require.NoError(t, err)
	assert.Len(t, links, 1)

	h.fake.noHierarchy = false
	h.fake.update(2, func(i *Issue) { i.UpdatedAt = new(h.now.Add(time.Minute)) })
	_, err = h.run()
	require.NoError(t, err)
	links, err = h.store.LinksByIssue(t.Context(), h.issue(2).ID)
	require.NoError(t, err)
	assert.Empty(t, links, "a supported read with no parent removes the source-managed link")
}

func TestRelationshipOnlyParentChangeReconcilesOnPeriodicRescan(t *testing.T) {
	h := newRunnerHarness(t, true, "")
	h.seed()
	_, err := h.run()
	require.NoError(t, err)
	issuesPath, notesPath := "/api/v4/projects/4242/issues", "/api/v4/projects/4242/issues/1/notes"
	notesBefore := len(h.fake.requestsTo(http.MethodGet, notesPath))

	// GitLab moves the task under another parent without advancing updated_at.
	h.fake.parents[2] = ""
	h.fake.parents[5] = "gid://gitlab/WorkItem/900001"
	_, err = h.run()
	require.NoError(t, err)
	reqs := h.fake.requestsTo(http.MethodGet, issuesPath)
	assert.NotEmpty(t, reqs[len(reqs)-1].Query.Get("updated_after"), "inside the rescan interval the run stays incremental")
	links, err := h.store.LinksByIssue(t.Context(), h.issue(2).ID)
	require.NoError(t, err)
	assert.Len(t, links, 1, "an incremental window cannot see a relationship-only change")

	h.now = h.now.Add(ParentRescanInterval)
	result, err := h.run()
	require.NoError(t, err)
	reqs = h.fake.requestsTo(http.MethodGet, issuesPath)
	assert.Empty(t, reqs[len(reqs)-1].Query.Get("updated_after"), "the rescan lists every eligible issue")
	assert.Zero(t, result.Import.Created+result.Import.Comments)
	assert.Equal(t, 5, h.count())
	assert.Len(t, h.fake.requestsTo(http.MethodGet, notesPath), notesBefore, "the rescan reads notes only for changed issues")
	links, err = h.store.LinksByIssue(t.Context(), h.issue(2).ID)
	require.NoError(t, err)
	assert.Empty(t, links, "the rescan removes the stale source parent")
	links, err = h.store.LinksByIssue(t.Context(), h.issue(5).ID)
	require.NoError(t, err)
	require.Len(t, links, 1)
	assert.Equal(t, h.issue(1).ID, links[0].ToIssueID)
	require.NotNil(t, h.cursor())
	assert.Equal(t, h.now, *h.cursor(), "the rescan checkpoint never resets the content cursor")

	_, err = h.run()
	require.NoError(t, err)
	reqs = h.fake.requestsTo(http.MethodGet, issuesPath)
	assert.NotEmpty(t, reqs[len(reqs)-1].Query.Get("updated_after"), "the next run is incremental again")
}

func TestNarrowedCutoffKeepsImportedChildrenInParentRescans(t *testing.T) {
	h := newRunnerHarness(t, true, "")
	h.seed()
	_, err := h.run()
	require.NoError(t, err)
	// Narrow the cutoff past children 2 and 3; only 4 and 5 stay eligible.
	cutoff := h.issue(3).UpdatedAt.Add(30 * time.Second)
	h.rebind(func(c *Config) { c.Since = cutoff.Format(time.RFC3339) })
	_, err = h.run()
	require.NoError(t, err)
	child, closed := h.issue(2), h.issue(3)
	// Give excluded child 2 different upstream content and a newer timestamp
	// that still precedes the cutoff so accidental reimport would fail.
	h.fake.update(2, func(i *Issue) {
		i.Title = "Excluded upstream title"
		i.Description = new("Excluded upstream description")
		i.UpdatedAt = new(cutoff.Add(-15 * time.Second))
	})
	// A local parent belongs to the user, not to sync.
	_, err = h.store.CreateLink(t.Context(), db.CreateLinkParams{FromIssueID: h.issue(4).ID, ToIssueID: h.issue(5).ID, Type: "parent", Author: "worker"})
	require.NoError(t, err)

	// Relationship-only edits upstream: 2 loses its parent, 3 gains one, and
	// 4 gets a GitLab parent that conflicts with its local parent.
	h.fake.parents[2] = ""
	h.fake.parents[3] = "gid://gitlab/WorkItem/900001"
	h.fake.external[4] = false
	h.fake.parents[4] = "gid://gitlab/WorkItem/900001"
	notesBefore := len(h.fake.requestsTo(http.MethodGet, "/api/v4/projects/4242/issues/1/notes"))
	h.now = h.now.Add(ParentRescanInterval)
	result, err := h.run()
	require.NoError(t, err)
	assert.Zero(t, result.Import.Created+result.Import.Comments)
	assert.Equal(t, 5, h.count())

	links, err := h.store.LinksByIssue(t.Context(), child.ID)
	require.NoError(t, err)
	assert.Empty(t, links, "an excluded imported child still loses its stale GitLab parent")
	links, err = h.store.LinksByIssue(t.Context(), closed.ID)
	require.NoError(t, err)
	require.Len(t, links, 1, "an excluded imported child gains its new GitLab parent")
	assert.Equal(t, h.issue(1).ID, links[0].ToIssueID)
	links, err = h.store.LinksByIssue(t.Context(), h.issue(4).ID)
	require.NoError(t, err)
	require.Len(t, links, 1)
	assert.Equal(t, h.issue(5).ID, links[0].ToIssueID, "a local parent is never replaced by a GitLab parent")

	assert.Equal(t, child.Title, h.issue(2).Title, "excluded content is not reimported")
	assert.Equal(t, child.Body, h.issue(2).Body, "excluded description is not reimported")
	assert.Equal(t, child.UpdatedAt, h.issue(2).UpdatedAt)
	assert.Len(t, h.fake.requestsTo(http.MethodGet, "/api/v4/projects/4242/issues/1/notes"), notesBefore, "excluded issues fetch no notes")
}

func TestIssueMissedByPageShiftImportsCompleteNotesOnRescan(t *testing.T) {
	h := newRunnerHarness(t, true, "")
	h.seed()
	h.fake.notes[3] = []Note{
		{ID: 81, Body: "older note on the missed issue", CreatedAt: new(h.now.Add(-time.Hour))},
		{ID: 82, Body: "second note on the missed issue", CreatedAt: new(h.now.Add(-time.Hour + time.Second))},
	}
	h.fake.update(3, func(i *Issue) { i.UserNotesCount = 2 })
	// Offset pagination by updated_at: issue 1 updates after page 1, so page 2
	// starts one row later and issue 3 is never listed in this run.
	var shifted atomic.Bool
	h.fake.hold = func(m, p string, r *http.Request) {
		if m == http.MethodGet && p == "/api/v4/projects/4242/issues" && r.URL.Query().Get("page") == "2" && shifted.CompareAndSwap(false, true) {
			h.fake.update(1, func(i *Issue) { i.UpdatedAt = new(h.now) })
		}
	}
	result, err := h.run()
	require.NoError(t, err)
	require.True(t, shifted.Load())
	assert.Equal(t, 4, result.Import.Created, "the page shift hid one issue")
	h.fake.hold = nil

	h.now = h.now.Add(ParentRescanInterval)
	result, err = h.run()
	require.NoError(t, err)
	assert.Equal(t, 1, result.Import.Created)
	comments, err := h.store.CommentsByIssue(t.Context(), h.issue(3).ID)
	require.NoError(t, err)
	require.Len(t, comments, 2, "a first import fetches its complete note history")

	h.now = h.now.Add(ParentRescanInterval)
	result, err = h.run()
	require.NoError(t, err)
	assert.Zero(t, result.Import.Created+result.Import.Comments)
	comments, err = h.store.CommentsByIssue(t.Context(), h.issue(3).ID)
	require.NoError(t, err)
	assert.Len(t, comments, 2)
}

func TestImportedIssueMissedByPageShiftImportsNewCommentOnRescan(t *testing.T) {
	h := newRunnerHarness(t, true, "")
	h.seed()
	_, err := h.run()
	require.NoError(t, err)

	// Between polls issues 5 and 4 change, then issue 3 gains a comment.
	h.fake.update(5, func(i *Issue) { i.Title = "Quiet, retitled"; i.UpdatedAt = new(h.now.Add(time.Minute)) })
	h.fake.update(4, func(i *Issue) { i.Title = "Epic child, retitled"; i.UpdatedAt = new(h.now.Add(2 * time.Minute)) })
	commentedAt := h.now.Add(3 * time.Minute)
	h.fake.notes[3] = []Note{{ID: 91, Body: "new comment on an imported issue", CreatedAt: new(commentedAt)}}
	h.fake.update(3, func(i *Issue) { i.UserNotesCount = 1; i.UpdatedAt = new(commentedAt) })
	// Issue 5 updates after page 1, so page 2 skips issue 3.
	var shifted atomic.Bool
	h.fake.hold = func(m, p string, r *http.Request) {
		if m == http.MethodGet && p == "/api/v4/projects/4242/issues" && r.URL.Query().Get("page") == "2" && shifted.CompareAndSwap(false, true) {
			h.fake.update(5, func(i *Issue) { i.UpdatedAt = new(h.now) })
		}
	}
	_, err = h.run()
	require.NoError(t, err)
	require.True(t, shifted.Load())
	h.fake.hold = nil
	comments, err := h.store.CommentsByIssue(t.Context(), h.issue(3).ID)
	require.NoError(t, err)
	require.Empty(t, comments, "the page shift hid the commented issue")
	_, err = h.run()
	require.NoError(t, err)
	require.True(t, h.cursor().Add(-2*time.Minute).After(commentedAt), "the cursor moved past the missed update")

	h.now = h.now.Add(ParentRescanInterval)
	result, err := h.run()
	require.NoError(t, err)
	assert.Equal(t, 1, result.Import.Comments)
	comments, err = h.store.CommentsByIssue(t.Context(), h.issue(3).ID)
	require.NoError(t, err)
	require.Len(t, comments, 1, "the rescan recovers the missed comment")

	h.now = h.now.Add(ParentRescanInterval)
	notesBefore := len(h.fake.requestsTo(http.MethodGet, "/api/v4/projects/4242/issues/3/notes"))
	result, err = h.run()
	require.NoError(t, err)
	assert.Zero(t, result.Import.Comments)
	assert.Len(t, h.fake.requestsTo(http.MethodGet, "/api/v4/projects/4242/issues/3/notes"), notesBefore, "an imported version fetches no notes again")
	comments, err = h.store.CommentsByIssue(t.Context(), h.issue(3).ID)
	require.NoError(t, err)
	assert.Len(t, comments, 1)
}

func TestFailedRescanRetriesOnNextRun(t *testing.T) {
	h := newRunnerHarness(t, true, "")
	h.seed()
	_, err := h.run()
	require.NoError(t, err)
	h.now = h.now.Add(ParentRescanInterval)
	h.fake.fail(http.MethodPost, "/api/graphql", 500, 500, 500, 500)
	_, err = h.run()
	require.ErrorContains(t, err, "HTTP 500")
	h.fake.parents[2] = ""
	_, err = h.run()
	require.NoError(t, err)
	reqs := h.fake.requestsTo(http.MethodGet, "/api/v4/projects/4242/issues")
	assert.Empty(t, reqs[len(reqs)-1].Query.Get("updated_after"), "a failed rescan is not recorded as done")
	links, err := h.store.LinksByIssue(t.Context(), h.issue(2).ID)
	require.NoError(t, err)
	assert.Empty(t, links)
}

func TestOneWayImportsUpstreamStatusAndNeverWrites(t *testing.T) {
	h := newRunnerHarness(t, true, "")
	h.seed()
	_, err := h.run()
	require.NoError(t, err)
	_, _, _, err = h.store.CloseIssue(t.Context(), h.issue(5).ID, "done", "worker", "local close", nil)
	require.NoError(t, err)
	h.fake.update(4, func(i *Issue) { i.State = "closed"; i.ClosedAt = new(h.now); i.UpdatedAt = new(h.now) })
	result, err := h.run()
	require.NoError(t, err)
	assert.Zero(t, result.StatusUpdated)
	assert.Empty(t, h.fake.writes)
	assert.Equal(t, "closed", h.issue(4).Status)
	assert.Empty(t, h.fake.requestsTo(http.MethodPut, "/"))
}

func pending(t *testing.T, h *runnerHarness) int {
	t.Helper()
	n, err := h.store.CountPendingIssueStatuses(t.Context(), h.binding.ID)
	require.NoError(t, err)
	return n
}

func TestTwoWayDeliversLocalCloseAndReopenOnce(t *testing.T) {
	h := newRunnerHarness(t, true, "two-way")
	h.seed()
	_, err := h.run()
	require.NoError(t, err)
	_, _, _, err = h.store.CloseIssue(t.Context(), h.issue(5).ID, "wontfix", "worker", "local close", nil)
	require.NoError(t, err)
	assert.Equal(t, 1, pending(t, h))
	_, err = h.run()
	require.NoError(t, err)
	assert.Equal(t, []string{"5:close"}, h.fake.writes)
	assert.Zero(t, pending(t, h))
	issue := h.issue(5)
	assert.Equal(t, "closed", issue.Status)
	require.NotNil(t, issue.ClosedReason)
	assert.Equal(t, "wontfix", *issue.ClosedReason, "delivery acknowledgement keeps the local close reason")

	_, err = h.run()
	require.NoError(t, err)
	assert.Len(t, h.fake.writes, 1, "a verified delivery is not repeated")

	_, _, _, err = h.store.ReopenIssue(t.Context(), issue.ID, "worker")
	require.NoError(t, err)
	_, err = h.run()
	require.NoError(t, err)
	assert.Equal(t, []string{"5:close", "5:reopen"}, h.fake.writes)
}

func TestTwoWayRetriesAmbiguousWriteAndImportsUpstreamClose(t *testing.T) {
	h := newRunnerHarness(t, true, "two-way")
	h.seed()
	_, err := h.run()
	require.NoError(t, err)
	_, _, _, err = h.store.CloseIssue(t.Context(), h.issue(5).ID, "done", "worker", "local close", nil)
	require.NoError(t, err)
	h.fake.fail(http.MethodPut, "/api/v4/projects/4242/issues/5", http.StatusBadGateway)
	_, _ = h.run()
	assert.Empty(t, h.fake.writes, "the gateway failed before GitLab applied the change")
	assert.Len(t, h.fake.requestsTo(http.MethodPut, "/api/v4/projects/4242/issues/5"), 1, "mutations are never retried inside one run")
	assert.Equal(t, 1, pending(t, h))
	_, err = h.run()
	require.ErrorIs(t, err, db.ErrIssueSyncAlreadyRunning, "an ambiguous write fences the binding until the stale claim expires")
	h.now = h.now.Add(issuesync.DefaultStaleLockTTL)
	// The interrupted lap resumes after the ambiguous item; the next lap
	// re-reads GitLab, finds it still open, and delivers once.
	for range 2 {
		_, err = h.run()
		require.NoError(t, err)
	}
	assert.Equal(t, []string{"5:close"}, h.fake.writes)
	assert.Zero(t, pending(t, h))

	h.fake.update(4, func(i *Issue) { i.State = "closed"; i.ClosedAt = new(h.now); i.UpdatedAt = new(h.now) })
	result, err := h.run()
	require.NoError(t, err)
	assert.Equal(t, 1, result.StatusUpdated)
	assert.Equal(t, "closed", h.issue(4).Status)
}

// cancelInside cancels the run while GitLab is serving the matching request,
// then holds the response until the client has abandoned it.
func cancelInside(h *runnerHarness, method, path string) (context.Context, *atomic.Int32) {
	ctx, cancel := context.WithCancel(h.t.Context())
	h.t.Cleanup(cancel)
	var hits atomic.Int32
	h.fake.hold = func(m, p string, r *http.Request) {
		if m != method || p != path || hits.Add(1) > 1 {
			return
		}
		cancel()
		<-r.Context().Done()
	}
	return ctx, &hits
}

func TestCancellationAfterStatusDispatchRetainsClaim(t *testing.T) {
	h := newRunnerHarness(t, true, "two-way")
	h.seed()
	_, err := h.run()
	require.NoError(t, err)
	_, _, _, err = h.store.CloseIssue(t.Context(), h.issue(5).ID, "done", "worker", "local close", nil)
	require.NoError(t, err)
	ctx, hits := cancelInside(h, http.MethodPut, "/api/v4/projects/4242/issues/5")
	h.now = h.now.Add(10 * time.Minute)
	_, err = h.runner.RunOnce(ctx, h.binding.ID)
	require.ErrorIs(t, err, context.Canceled, "the cancellation stays the cause")
	require.Equal(t, int32(1), hits.Load())
	assert.Equal(t, []string{"5:close"}, h.fake.writes, "GitLab received and applied the PUT")
	h.fake.hold = nil

	_, err = h.run()
	require.ErrorIs(t, err, db.ErrIssueSyncAlreadyRunning, "a dispatched write keeps the claim until stale recovery")
	h.now = h.now.Add(issuesync.DefaultStaleLockTTL)
	for range 2 {
		_, err = h.run()
		require.NoError(t, err)
	}
	assert.Equal(t, []string{"5:close"}, h.fake.writes, "recovery re-reads GitLab instead of resending")
	assert.Zero(t, pending(t, h))
}

func TestCancellationBeforeStatusDispatchReleasesClaim(t *testing.T) {
	h := newRunnerHarness(t, true, "two-way")
	h.seed()
	_, err := h.run()
	require.NoError(t, err)
	_, _, _, err = h.store.CloseIssue(t.Context(), h.issue(5).ID, "done", "worker", "local close", nil)
	require.NoError(t, err)
	// The pre-write status read is cancelled, so no PUT is ever sent.
	ctx, hits := cancelInside(h, http.MethodGet, "/api/v4/projects/4242/issues/5")
	h.now = h.now.Add(10 * time.Minute)
	_, err = h.runner.RunOnce(ctx, h.binding.ID)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, int32(1), hits.Load())
	assert.Empty(t, h.fake.requestsTo(http.MethodPut, "/api/v4/projects/4242/issues/5"))
	h.fake.hold = nil

	_, err = h.run()
	require.NoError(t, err, "an undispatched write releases the claim at once")
	// The shared runner resumes its lap after the interrupted item, so the
	// next lap delivers.
	_, err = h.run()
	require.NoError(t, err)
	assert.Equal(t, []string{"5:close"}, h.fake.writes)
}

func TestReplacementIssueWithSameIIDIsNeverWritten(t *testing.T) {
	h := newRunnerHarness(t, true, "two-way")
	h.seed()
	_, err := h.run()
	require.NoError(t, err)
	_, _, _, err = h.store.CloseIssue(t.Context(), h.issue(5).ID, "done", "worker", "local close", nil)
	require.NoError(t, err)
	// GitLab deleted issue 5 and a new issue now holds the same IID.
	h.fake.update(5, func(i *Issue) { i.ID = 900099; i.Title = "Replacement" })
	for range 3 {
		_, err = h.run()
		require.NoError(t, err)
	}
	assert.Empty(t, h.fake.requestsTo(http.MethodPut, "/api/v4/projects/4242/issues/5"), "an IID now naming another issue is never written")
	assert.Empty(t, h.fake.writes)
	assert.Equal(t, 1, pending(t, h), "the intent stays pending for an operator")
	assert.NotEmpty(t, h.warnings)
	assert.Contains(t, h.warnings[len(h.warnings)-1], "GitLab status issue identity changed")
}

func TestModeTransitionsHonourDisableAndCancellation(t *testing.T) {
	h := newRunnerHarness(t, true, "two-way")
	h.seed()
	_, err := h.run()
	require.NoError(t, err)
	_, err = syncfixture.DisableSingleIssueSyncBinding(t.Context(), h.store, h.project.ID)
	require.NoError(t, err)
	_, _, _, err = h.store.CloseIssue(t.Context(), h.issue(5).ID, "done", "worker", "paused close", nil)
	require.NoError(t, err)
	assert.Equal(t, 1, pending(t, h), "a paused two-way binding retains intent")
	_, err = h.run()
	require.Error(t, err, "a disabled binding does not run")
	assert.Empty(t, h.fake.writes)

	h.rebind(func(c *Config) { c.StatusSync = "one-way" })
	assert.Zero(t, pending(t, h), "switching to one-way cancels pending intent")
	_, err = h.run()
	require.NoError(t, err)
	h.rebind(func(c *Config) { c.StatusSync = "two-way" })
	_, err = h.run()
	require.NoError(t, err)
	assert.Empty(t, h.fake.writes, "returning to two-way does not replay historical closes")
}

func TestTwoWayBackfillsLocatorsForIssuesImportedBefore(t *testing.T) {
	h := newRunnerHarness(t, true, "")
	h.seed()
	_, err := h.run()
	require.NoError(t, err)
	h.rebind(func(c *Config) { c.StatusSync = "two-way" })
	// No upstream change: content fetches nothing new, so locators come from
	// the bounded locator scan.
	_, _, _, err = h.store.CloseIssue(t.Context(), h.issue(5).ID, "done", "worker", "local close", nil)
	require.NoError(t, err)
	for range 3 {
		_, err = h.run()
		require.NoError(t, err)
	}
	assert.NotEmpty(t, h.warnings, "intent waits, blocked, until a verified locator exists")
	assert.Equal(t, []string{"5:close"}, h.fake.writes)
}

func labelNames(labels []db.IssueLabel) []string {
	out := make([]string, 0, len(labels))
	for _, l := range labels {
		out = append(out, l.Label)
	}
	return out
}

func TestTitlePrefixToggleRefreshesTitlesAndSourceTag(t *testing.T) {
	h := newRunnerHarness(t, true, "")
	h.seed()
	_, err := h.run()
	require.NoError(t, err)
	assert.Equal(t, "[GitLab #5] Quiet", h.issue(5).Title)

	h.rebind(func(c *Config) { c.TitlePrefix = new(false) })
	_, err = h.run()
	require.NoError(t, err)
	assert.Equal(t, "Quiet", h.issue(5).Title)
	labels, err := h.store.LabelsByIssue(t.Context(), h.issue(5).ID)
	require.NoError(t, err)
	assert.Contains(t, labelNames(labels), "gitlab")

	h.rebind(func(c *Config) { c.TitlePrefix = new(true) })
	_, err = h.run()
	require.NoError(t, err)
	assert.Equal(t, "[GitLab #5] Quiet", h.issue(5).Title)
	labels, err = h.store.LabelsByIssue(t.Context(), h.issue(5).ID)
	require.NoError(t, err)
	assert.NotContains(t, labelNames(labels), "gitlab")
	assert.Equal(t, 5, h.count())
}

// Kata stores source versions at millisecond precision, so a finer upstream
// timestamp for the imported version is not a newer version.
func TestNewerThanImportComparesAtStoredPrecision(t *testing.T) {
	updated := time.Date(2026, 11, 20, 12, 0, 0, 123456789, time.UTC)
	stored := updated.Truncate(time.Millisecond)
	issue := Issue{ID: 900003, UpdatedAt: &updated}
	assert.False(t, newerThanImport(issue, map[string]*time.Time{IssueExternalID(issue.ID): &stored}))
	assert.True(t, newerThanImport(issue, map[string]*time.Time{IssueExternalID(issue.ID): new(stored.Add(-time.Millisecond))}))
	assert.True(t, newerThanImport(issue, map[string]*time.Time{IssueExternalID(issue.ID): nil}), "an unknown version counts as newer")
	assert.True(t, newerThanImport(issue, map[string]*time.Time{}), "an unimported issue counts as newer")
	assert.False(t, newerThanImport(issue, nil), "only rescans compare versions")
}

func (h *runnerHarness) repeat(issue db.Issue) {
	h.t.Helper()
	_, err := h.store.CreateRecurrenceForIssue(h.t.Context(), db.CreateRecurrenceForIssueIn{
		IssueID: issue.ID, IfMatchRev: &issue.Revision,
		Recurrence: db.CreateRecurrenceIn{ProjectID: h.project.ID, Actor: "worker", Rule: "FREQ=WEEKLY", DTStart: "2026-10-12", Timezone: "UTC", Template: db.RecurrenceTemplate{Title: issue.Title}},
	})
	require.NoError(h.t, err)
}

func (h *runnerHarness) move(iid int) {
	h.t.Helper()
	h.fake.update(iid, func(i *Issue) {
		require.NoError(h.t, json.Unmarshal([]byte(`{"state":"closed","moved_to_id":910005}`), i))
		i.ClosedAt, i.UpdatedAt = new(h.now), new(h.now)
	})
}

func TestMovedIssueKeepsBlockingWithoutRepeating(t *testing.T) {
	for _, mode := range []string{"one-way", "two-way"} {
		t.Run(mode, func(t *testing.T) {
			h := newRunnerHarness(t, true, mode)
			h.fake.addIssue(1, "Weekly report", "opened", h.now)
			h.fake.addIssue(2, "Publish", "opened", h.now)
			_, err := h.run()
			require.NoError(t, err)
			blocker, waiting := h.issue(1), h.issue(2)
			h.repeat(blocker)
			_, err = h.store.CreateLink(t.Context(), db.CreateLinkParams{
				FromIssueID: blocker.ID, ToIssueID: waiting.ID, Type: "blocks", Author: "worker",
			})
			require.NoError(t, err)
			h.move(1)
			h.fake.notes[1] = []Note{
				{ID: 71, System: true, Body: "moved to example-group/old-project#3"},
				{ID: 72, System: true, Body: "moved to example-group/other-project#5"},
			}
			for _, advance := range []time.Duration{0, 0, ParentRescanInterval} {
				h.now = h.now.Add(advance)
				_, err = h.run()
				require.NoError(t, err)
				assert.Equal(t, "open", h.issue(1).Status)
				ready, err := h.store.ReadyIssues(t.Context(), h.project.ID, 0, db.ReadyIssuesFilter{})
				require.NoError(t, err)
				for _, issue := range ready {
					assert.NotEqual(t, waiting.ID, issue.ID)
				}
				assert.Equal(t, 2, h.count())
				comments, err := h.store.CommentsByIssue(t.Context(), blocker.ID)
				require.NoError(t, err)
				require.Len(t, comments, 1)
				assert.Equal(t, "gitlab-sync", comments[0].Author)
				assert.Equal(t, "This issue was moved to example-group/other-project#5 in GitLab. While GitLab shows it as moved, this task doesn't follow its GitLab status, and closing or reopening the task sends nothing to GitLab. Close the task when the work is finished, or reopen it if it was closed too early. Old issue: "+h.fake.project.WebURL+"/-/issues/1", comments[0].Body)
				assert.Empty(t, h.warnings)
			}
		})
	}
}

func TestMovedBeforeImportIsSkipped(t *testing.T) {
	h := newRunnerHarness(t, true, "two-way")
	for iid := 1; iid <= 2; iid++ {
		h.fake.addIssue(iid, "Already moved", "opened", h.now)
		h.move(iid)
		_, err := h.run()
		require.NoError(t, err)
		assert.Zero(t, h.count())
	}
	assert.Empty(t, h.fake.requestsTo(http.MethodPost, "/api/graphql"))
	assert.Empty(t, h.fake.requestsTo(http.MethodGet, "/api/v4/projects/4242/issues/"))
}

func TestMovedIssueAcceptsLocalStatusWithoutWriting(t *testing.T) {
	h := newRunnerHarness(t, true, "two-way")
	h.fake.addIssue(1, "Report", "opened", h.now)
	_, err := h.run()
	require.NoError(t, err)
	h.move(1)
	_, err = h.run()
	require.NoError(t, err)
	id := h.issue(1).ID
	for _, status := range []string{"closed", "open"} {
		if status == "closed" {
			_, _, _, err = h.store.CloseIssue(t.Context(), id, "wontfix", "worker", "local close", nil)
		} else {
			_, _, _, err = h.store.ReopenIssue(t.Context(), id, "worker")
		}
		require.NoError(t, err)
		require.Equal(t, 1, pending(t, h))
		for range 2 {
			_, err = h.run()
			require.NoError(t, err)
			assert.Zero(t, pending(t, h))
			assert.Empty(t, h.fake.writes)
			assert.Empty(t, h.warnings)
			assert.Equal(t, status, h.issue(1).Status)
		}
	}
}

func TestMovedIssueRescansSkipUnchangedNotesAfterUpgrade(t *testing.T) {
	h := newRunnerHarness(t, true, "")
	h.fake.addIssue(1, "Report", "closed", h.now.Add(-time.Hour))
	_, err := h.run()
	require.NoError(t, err)
	id := h.issue(1).ID

	// An older sync imported the closure without recognizing the move.
	h.fake.update(1, func(i *Issue) { i.MovedToID = new(int64(910005)) })
	h.fake.notes[1] = []Note{{ID: 71, System: true, Body: "moved to example-group/other-project#5"}}
	for range 2 {
		h.now = h.now.Add(ParentRescanInterval)
		_, err = h.run()
		require.NoError(t, err)
		issue := h.issue(1)
		assert.Equal(t, "closed", issue.Status)
		assert.Equal(t, new("done"), issue.ClosedReason)
		comments, err := h.store.CommentsByIssue(t.Context(), id)
		require.NoError(t, err)
		require.Len(t, comments, 1)
		assert.Contains(t, comments[0].Body, "another project")
	}
	assert.Empty(t, h.fake.requestsTo(http.MethodGet, "/api/v4/projects/4242/issues/1/notes"))
}

func TestMovedFinishedIssueKeepsClosure(t *testing.T) {
	h := newRunnerHarness(t, true, "")
	h.fake.addIssue(1, "Report", "closed", h.now)
	_, err := h.run()
	require.NoError(t, err)
	before := h.issue(1)
	h.move(1)
	_, err = h.run()
	require.NoError(t, err)
	after := h.issue(1)
	assert.Equal(t, "closed", after.Status)
	assert.Equal(t, before.ClosedReason, after.ClosedReason)
	assert.Equal(t, before.ClosedAt, after.ClosedAt)
	comments, err := h.store.CommentsByIssue(t.Context(), before.ID)
	require.NoError(t, err)
	require.Len(t, comments, 1)
	assert.Contains(t, comments[0].Body, "moved to another project in GitLab")
}

func TestDuplicateClosesWithoutRepeating(t *testing.T) {
	for _, mode := range []string{"one-way", "two-way"} {
		t.Run(mode, func(t *testing.T) {
			h := newRunnerHarness(t, true, mode)
			h.fake.addIssue(1, "Report", "opened", h.now)
			_, err := h.run()
			require.NoError(t, err)
			h.repeat(h.issue(1))
			h.fake.update(1, func(i *Issue) {
				require.NoError(t, json.Unmarshal([]byte(`{"state":"closed","_links":{"closed_as_duplicate_of":"https://gitlab.example/api/v4/projects/4242/issues/2"}}`), i))
				i.ClosedAt, i.UpdatedAt = new(h.now), new(h.now)
			})
			_, err = h.run()
			require.NoError(t, err)
			issue := h.issue(1)
			assert.Equal(t, "closed", issue.Status)
			assert.Equal(t, new("wontfix"), issue.ClosedReason)
			assert.Equal(t, 1, h.count())
		})
	}
}

func TestMovedIssueKeepsEditsDuringNotesRead(t *testing.T) {
	h := newRunnerHarness(t, true, "")
	h.fake.addIssue(1, "First", "opened", h.now)
	h.fake.addIssue(2, "Second", "closed", h.now)
	_, err := h.run()
	require.NoError(t, err)
	first, second := h.issue(1), h.issue(2)
	h.move(1)
	h.move(2)
	h.fake.update(1, func(i *Issue) {
		i.Title = "Updated"
		i.UserNotesCount = 1
	})
	h.fake.notes[1] = []Note{{ID: 71, Body: "moved to example-group/wrong#1"}}
	h.fake.hold = func(_, path string, r *http.Request) {
		if path != "/api/v4/projects/4242/issues/1/notes" {
			return
		}
		_, _, _, closeErr := h.store.CloseIssue(r.Context(), first.ID, "wontfix", "worker", "local close", nil)
		assert.NoError(t, closeErr)
		_, _, _, reopenErr := h.store.ReopenIssue(r.Context(), second.ID, "worker")
		assert.NoError(t, reopenErr)
	}
	_, err = h.run()
	require.NoError(t, err)
	assert.Equal(t, new("wontfix"), h.issue(1).ClosedReason)
	assert.Equal(t, "[GitLab #1] Updated", h.issue(1).Title)
	assert.Equal(t, "open", h.issue(2).Status)
	comments, err := h.store.CommentsByIssue(t.Context(), first.ID)
	require.NoError(t, err)
	require.Len(t, comments, 2)
	for _, comment := range comments {
		if comment.Author == actorGitLab {
			assert.Contains(t, comment.Body, "moved to another project in GitLab")
		} else {
			assert.Equal(t, "moved to example-group/wrong#1", comment.Body)
		}
	}
}
