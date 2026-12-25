package synccmd

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/pkg/client/generated"
)

type museTest struct {
	t   *testing.T
	env *testenv.Env
	dir string
	pid int64
	at  time.Time // taken_at of the last snapshot
}

func newMuseTest(t *testing.T) *museTest {
	t.Helper()
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	return &museTest{t: t, env: env, dir: dir, pid: pid, at: time.Now().Add(-time.Hour)}
}

func writeMuseSnapshot(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "snapshot.json")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

// snapshot writes a snapshot taken one second after the last one.
func (m *museTest) snapshot(items ...museItem) string {
	m.t.Helper()
	m.at = m.at.Add(time.Second)
	data, err := json.Marshal(map[string]any{"taken_at": m.at, "items": append([]museItem{}, items...)})
	require.NoError(m.t, err)
	return writeMuseSnapshot(m.t, string(data))
}

// run reconciles the snapshot at path with any extra global flags.
func (m *museTest) run(path string, flags ...string) (string, error) {
	m.t.Helper()
	out, _, err := realdaemon.RunCLIWithErr(m.t, m.env, m.dir,
		append(flags, "sync", "muse", "reconcile", "--snapshot", path)...)
	return out, err
}

func (m *museTest) reconcile(items ...museItem) museResult {
	m.t.Helper()
	out, err := m.run(m.snapshot(items...), "--json")
	require.NoError(m.t, err)
	var got museResult
	require.NoError(m.t, json.Unmarshal([]byte(out), &got))
	return got
}

// issue returns the status and metadata of a qualified or short ref.
func (m *museTest) issue(ref string) (db.Issue, map[string]string) {
	m.t.Helper()
	if _, short, qualified := strings.Cut(ref, "#"); qualified {
		ref = short
	}
	shown := realdaemon.FetchIssueViaHTTP(m.t, m.env, m.pid, ref)
	issue, err := m.env.DB.IssueByID(m.t.Context(), shown.Issue.ID)
	require.NoError(m.t, err)
	meta := map[string]string{}
	require.NoError(m.t, json.Unmarshal([]byte(issue.Metadata), &meta))
	return issue, meta
}

func (m *museTest) status(ref string) string {
	m.t.Helper()
	issue, _ := m.issue(ref)
	return issue.Status
}

func (m *museTest) issueCount() int {
	m.t.Helper()
	issues, err := m.env.DB.ListAllIssues(m.t.Context(), db.ListAllIssuesParams{})
	require.NoError(m.t, err)
	return len(issues)
}

// intercept sends later commands through a proxy that runs answer before each
// request reaches the daemon. A true return means answer wrote the response.
func (m *museTest) intercept(answer func(http.ResponseWriter, *http.Request) bool) {
	m.t.Helper()
	target, err := url.Parse(m.env.URL)
	require.NoError(m.t, err)
	// Rewrite adds no forwarding headers, which would make the daemon refuse
	// writes.
	proxy := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(target) }}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if answer(w, r) {
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	m.t.Cleanup(server.Close)
	m.env = &testenv.Env{URL: server.URL, DB: m.env.DB}
}

// closeAs closes the issue for a reason other than done.
func (m *museTest) closeAs(ref, reason string, evidence ...generated.Evidence) {
	m.t.Helper()
	response, err := clitest.APIClient(m.t, m.env.URL).CloseIssueWithResponse(m.t.Context(), &generated.CloseIssueRequestOptions{
		PathParams: &generated.CloseIssuePath{ProjectID: m.pid, Ref: ref},
		Body: &generated.CloseIssueBody{
			Actor: new("tester"), Reason: new(generated.CloseActionRequestBodyReason(reason)),
			Message:  new("Nobody will do this example work here, so the issue is being closed."),
			Evidence: evidence,
		},
	})
	require.NoError(m.t, err)
	require.Equal(m.t, http.StatusOK, response.StatusCode, string(response.Body))
}

// linked creates an issue linked to the item id, as a person would by hand.
func (m *museTest) linked(id, status, seen string) string {
	m.t.Helper()
	ref := realdaemon.CreateIssue(m.t, m.env, m.pid, "Linked work "+id)
	realdaemon.SetIssueMetadata(m.t, m.env, m.pid, ref, "sync.muse.id", id)
	if seen != "" {
		realdaemon.SetIssueMetadata(m.t, m.env, m.pid, ref, "sync.muse.seen", seen)
	}
	switch status {
	case "closed":
		realdaemon.CloseIssue(m.t, m.env, m.pid, ref, "tester")
	case "wontfix":
		m.closeAs(ref, status)
	case "duplicate", "superseded":
		other := realdaemon.CreateIssue(m.t, m.env, m.pid, "Replacement for "+id)
		kind := map[string]string{"duplicate": "duplicate-of", "superseded": "superseded-by"}[status]
		m.closeAs(ref, status, generated.Evidence{Type: kind, IssueRef: &other})
	}
	return ref
}

func TestMuseReconcileCarriesAFinishedTaskToTheOtherSide(t *testing.T) {
	m := newMuseTest(t)
	venue := museItem{ID: "goal_000000000001", Status: "active", Title: "Book the venue"}
	invite := museItem{ID: "goal_000000000002", Status: "active", Title: "Send the invitations"}
	created := m.reconcile(venue, invite)
	require.Len(t, created.Applied, 2)
	venueRef, inviteRef := created.Applied[0].Issue, created.Applied[1].Issue

	// Closing the issue asks until a snapshot shows the item completed.
	realdaemon.CloseIssue(t, m.env, m.pid, strings.TrimPrefix(venueRef, "kata#"), "tester")
	want := []museRow{{ID: venue.ID, Issue: venueRef, Status: "completed"}}
	assert.Equal(t, want, m.reconcile(venue, invite).Ask)
	asked, err := m.run(m.snapshot(venue, invite), "--json")
	require.NoError(t, err)
	assert.JSONEq(t, `{"kata_api_version":1,"applied":[],"check":[],"review":[],"unchanged":1,`+
		`"ask":[{"id":"goal_000000000001","issue":"`+venueRef+`","status":"completed"}]}`, asked)
	venue.Status = "completed"
	got := m.reconcile(venue, invite)
	assert.Empty(t, got.Ask)
	assert.Equal(t, 2, got.Unchanged)

	// Completing the item closes the issue.
	invite.Status = "completed"
	got = m.reconcile(venue, invite)
	assert.Equal(t, []museRow{{ID: invite.ID, Issue: inviteRef, Change: "closed"}}, got.Applied)
	assert.Equal(t, "closed", m.status(inviteRef))

	out, err := m.run(m.snapshot(venue, invite), "--json")
	require.NoError(t, err)
	assert.JSONEq(t, `{"kata_api_version":1,"applied":[],"ask":[],"check":[],"review":[],"unchanged":2}`, out)
}

func TestMuseReconcileComparesItemIssueAndLastAgreedStatus(t *testing.T) {
	m := newMuseTest(t)
	cases := []struct {
		item, issue, seen    string
		change, ask, code    string
		wantStatus, wantSeen string
	}{
		{item: "active", issue: "open", wantStatus: "open"},
		{item: "active", issue: "open", seen: "active", wantStatus: "open", wantSeen: "active"},
		{item: "active", issue: "open", seen: "completed", wantStatus: "open", wantSeen: "active"},
		{item: "completed", issue: "closed", wantStatus: "closed", wantSeen: "completed"},
		{item: "completed", issue: "closed", seen: "active", wantStatus: "closed", wantSeen: "completed"},
		{item: "completed", issue: "closed", seen: "completed", wantStatus: "closed", wantSeen: "completed"},
		{item: "active", issue: "closed", ask: "completed", wantStatus: "closed"},
		{item: "active", issue: "closed", seen: "active", ask: "completed", wantStatus: "closed", wantSeen: "active"},
		{item: "active", issue: "closed", seen: "completed", change: "reopened", wantStatus: "open", wantSeen: "active"},
		{item: "completed", issue: "open", change: "closed", wantStatus: "closed", wantSeen: "completed"},
		{item: "completed", issue: "open", seen: "active", change: "closed", wantStatus: "closed", wantSeen: "completed"},
		{item: "completed", issue: "open", seen: "completed", ask: "active", wantStatus: "open", wantSeen: "completed"},
		{item: "active", issue: "wontfix", ask: "completed", wantStatus: "closed"},
		{item: "active", issue: "duplicate", code: "closed_as_duplicate", wantStatus: "closed"},
		{item: "active", issue: "superseded", seen: "active", code: "closed_as_superseded", wantStatus: "closed", wantSeen: "active"},
		{item: "completed", issue: "duplicate", wantStatus: "closed", wantSeen: "completed"},
		// A status nobody agreed on, as typed by hand, closes and reopens nothing.
		{item: "active", issue: "closed", seen: "complete", ask: "completed", wantStatus: "closed", wantSeen: "complete"},
		{item: "completed", issue: "open", seen: "complete", ask: "active", wantStatus: "open", wantSeen: "complete"},
		// A close or reopen that was never recorded: what Muse shows wins.
		{item: "active", issue: "open", seen: "changing", wantStatus: "open", wantSeen: "active"},
		{item: "completed", issue: "open", seen: "changing", change: "closed", wantStatus: "closed", wantSeen: "completed"},
		{item: "active", issue: "closed", seen: "changing", change: "reopened", wantStatus: "open", wantSeen: "active"},
	}
	items := make([]museItem, 0, len(cases))
	refs := make([]string, 0, len(cases))
	var applied, ask, review []museRow
	for i, tc := range cases {
		id := "item-" + strconv.Itoa(i)
		ref := m.linked(id, tc.issue, tc.seen)
		refs = append(refs, ref)
		items = append(items, museItem{ID: id, Status: tc.item, Title: "Linked work " + id})
		if tc.change != "" {
			applied = append(applied, museRow{ID: id, Issue: "kata#" + ref, Change: tc.change})
		}
		if tc.ask != "" {
			ask = append(ask, museRow{ID: id, Issue: "kata#" + ref, Status: tc.ask})
		}
		if tc.code != "" {
			review = append(review, museRow{ID: id, Issue: "kata#" + ref, Code: tc.code})
		}
	}

	got := m.reconcile(items...)

	assert.Equal(t, applied, got.Applied)
	assert.Equal(t, ask, got.Ask)
	assert.Equal(t, len(cases)-len(applied)-len(ask)-len(review), got.Unchanged)
	assert.Equal(t, review, got.Review)
	for i, tc := range cases {
		issue, meta := m.issue(refs[i])
		assert.Equal(t, tc.wantStatus, issue.Status, "case %d", i)
		assert.Equal(t, tc.wantSeen, meta["sync.muse.seen"], "case %d", i)
	}

	// Nothing says which of two issues an item stands for.
	first := m.linked("twice", "open", "")
	second := realdaemon.CreateIssue(t, m.env, m.pid, "Water the office plants")
	realdaemon.SetIssueMetadata(t, m.env, m.pid, second, "sync.muse.id", "twice")
	realdaemon.CloseIssue(t, m.env, m.pid, second, "tester")

	got = m.reconcile(museItem{ID: "twice", Status: "completed", Title: "Linked work twice"})

	require.Len(t, got.Review, 1)
	assert.Equal(t, "linked_twice", got.Review[0].Code)
	assert.ElementsMatch(t, []string{"kata#" + first, "kata#" + second}, got.Review[0].Candidates)
	assert.Empty(t, got.Applied)
	assert.Empty(t, got.Ask)
	assert.Zero(t, got.Unchanged)
	assert.Equal(t, "open", m.status(first))
}

func TestMuseReconcileCopiesAnItemOnce(t *testing.T) {
	m := newMuseTest(t)
	item := museItem{ID: "goal_000000000001", Status: "active", Title: "Book the venue", Body: "For twenty people."}
	done := museItem{ID: "goal_000000000002", Status: "completed", Title: "Order the chairs"}

	got := m.reconcile(item, done)

	require.Len(t, got.Applied, 1)
	assert.Equal(t, "created", got.Applied[0].Change)
	assert.Zero(t, got.Unchanged)
	ref := got.Applied[0].Issue
	issue, meta := m.issue(ref)
	assert.Equal(t, item.Title, issue.Title)
	assert.Equal(t, item.Body, issue.Body)
	assert.Equal(t, map[string]string{"sync.muse.id": item.ID, "sync.muse.seen": "active"}, meta)

	item.Title, item.Body = "Book a bigger venue", "For forty people."
	got = m.reconcile(item, done)
	assert.Empty(t, got.Applied)
	assert.Equal(t, 1, got.Unchanged)
	assert.Equal(t, 1, m.issueCount())
	issue, _ = m.issue(ref)
	assert.Equal(t, "Book the venue", issue.Title)
	assert.Equal(t, "For twenty people.", issue.Body)

	// A status that both sides already share is recorded without asking, as
	// after a close whose record never landed.
	realdaemon.CloseIssue(t, m.env, m.pid, strings.TrimPrefix(ref, "kata#"), "tester")
	item.Status = "completed"
	got = m.reconcile(item)
	assert.Empty(t, got.Ask)
	assert.Empty(t, got.Applied)
	_, meta = m.issue(ref)
	assert.Equal(t, "completed", meta["sync.muse.seen"])

	// The same errand under a new ID gets its own issue.
	again := museItem{ID: "goal_000000000003", Status: "active", Title: "Book the venue", Body: "For twenty people."}
	got = m.reconcile(item, again)
	require.Len(t, got.Applied, 1, got.Review)
	repeated := got.Applied[0].Issue
	assert.NotEqual(t, ref, repeated)

	// Unlinked while still listed, it gets an issue that is linked.
	_, short, _ := strings.Cut(repeated, "#")
	realdaemon.SetIssueMetadata(t, m.env, m.pid, short, "sync.muse.id", nil)
	got = m.reconcile(item, again)
	require.Len(t, got.Applied, 1, got.Review)
	assert.NotEqual(t, repeated, got.Applied[0].Issue)
	_, meta = m.issue(got.Applied[0].Issue)
	assert.Equal(t, again.ID, meta["sync.muse.id"])
}

func TestMuseReconcileNeverWritesForAMissingItem(t *testing.T) {
	m := newMuseTest(t)
	open := m.linked("last-seen-open", "open", "")
	m.linked("finished", "closed", "completed")
	closed := m.linked("closed-in-kata", "closed", "active")
	reopened := m.linked("reopened-in-kata", "open", "completed")

	got := m.reconcile()

	assert.ElementsMatch(t, []string{"last-seen-open", "closed-in-kata", "reopened-in-kata"}, got.Check)
	assert.Empty(t, got.Applied)
	assert.Empty(t, got.Ask)
	assert.Equal(t, "open", m.status(open))
	assert.Equal(t, "closed", m.status(closed))
	_, meta := m.issue(reopened)
	assert.Equal(t, "completed", meta["sync.muse.seen"])
}

func TestMuseReconcileRefusesTooManyChangesAndOlderSnapshots(t *testing.T) {
	m := newMuseTest(t)
	items := make([]museItem, 11)
	for i := range items {
		// Titles differ in every word so that none looks like another.
		word := strings.Repeat(string(rune('a'+i)), 8)
		items[i] = museItem{ID: "item-" + strconv.Itoa(i), Status: "active", Title: word}
	}
	created := m.reconcile(items...)
	require.Len(t, created.Applied, 11)
	for i := range items {
		items[i].Status = "completed"
	}
	extra := museItem{ID: "item-new", Status: "active", Title: "Water the office plants"}

	_, err := m.run(m.snapshot(append(items, extra)...), "--json")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "close 11")
	for _, row := range created.Applied {
		assert.Contains(t, err.Error(), row.Issue)
		assert.Equal(t, "open", m.status(row.Issue))
	}
	assert.Equal(t, 11, m.issueCount(), "a refused run creates nothing")

	items[10].Status = "active"
	got := m.reconcile(append(items, extra)...)
	assert.Len(t, got.Applied, 11, "ten closes and one create")

	got = m.reconcile(append(items, extra)...)
	assert.Empty(t, got.Applied)
	newest := m.at
	items[10].Status = "completed"
	m.at = newest.Add(-2 * time.Second)
	_, err = m.run(m.snapshot(append(items, extra)...), "--json")
	require.ErrorContains(t, err, "older")
	assert.Equal(t, "open", m.status(created.Applied[10].Issue))

	// The lookup rerun keeps the same time.
	m.at = newest.Add(-time.Second)
	assert.Len(t, m.reconcile(append(items, extra)...).Applied, 1)

	// Only one run at a time: another one changes nothing.
	home, err := config.KataHome()
	require.NoError(t, err)
	lock := flock.New(filepath.Join(home, museTakenAtFile+".lock"))
	locked, err := lock.TryLock()
	require.NoError(t, err)
	require.True(t, locked)
	items[10].Status = "active"
	_, err = m.run(m.snapshot(append(items, extra)...), "--json")
	require.ErrorContains(t, err, "another sync is running")
	_ = clitest.RequireCLIError(t, err, cli.ExitConflict)
	assert.Equal(t, "closed", m.status(created.Applied[10].Issue))
	require.NoError(t, lock.Unlock())

	// A run holds the lock through its last write.
	m.intercept(func(_ http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/metadata") {
			free, err := lock.TryLock()
			assert.NoError(t, err)
			assert.False(t, free)
		}
		return false
	})
	assert.Len(t, m.reconcile(append(items, extra)...).Applied, 1)
}

func TestMuseReconcileKeepsKataTextOutOfRefusals(t *testing.T) {
	m := newMuseTest(t)
	parentItem := museItem{ID: "goal_000000000001", Status: "active", Title: "Plan the offsite"}
	otherItem := museItem{ID: "goal_000000000002", Status: "active", Title: "Order the chairs"}
	created := m.reconcile(parentItem, otherItem)
	require.Len(t, created.Applied, 2)
	parent, other := created.Applied[0].Issue, created.Applied[1].Issue
	child := realdaemon.CreateIssue(t, m.env, m.pid, "Confidential child work")
	realdaemon.CreateLinkViaHTTP(t, m.env, m.pid, child, "parent", strings.TrimPrefix(parent, "kata#"))
	lookalike := realdaemon.CreateIssue(t, m.env, m.pid, "Reserve THE Catering!")
	parentItem.Status, otherItem.Status = "completed", "completed"
	catering := museItem{ID: "goal_000000000003", Status: "active", Title: "reserve the catering"}

	got := m.reconcile(parentItem, otherItem, catering)

	assert.Equal(t, []museRow{{ID: otherItem.ID, Issue: other, Change: "closed"}}, got.Applied)
	assert.Equal(t, []museRow{
		{ID: parentItem.ID, Issue: parent, Code: "parent_has_open_children"},
		{ID: catering.ID, Code: "duplicate_candidates", Candidates: []string{"kata#" + lookalike}},
	}, got.Review)
	for _, flags := range [][]string{{"--json"}, {"--agent"}, nil} {
		out, err := m.run(m.snapshot(parentItem, otherItem, catering), flags...)
		require.NoError(t, err)
		assert.Contains(t, out, "parent_has_open_children")
		assert.Contains(t, out, lookalike)
		assert.NotContains(t, out, "Confidential")
		assert.NotContains(t, out, "Catering!")
	}

	realdaemon.SetIssueMetadata(t, m.env, m.pid, lookalike, "sync.muse.id", catering.ID)
	got = m.reconcile(parentItem, otherItem, catering)
	assert.Len(t, got.Review, 1)
	assert.Equal(t, 3, m.issueCount()-1, "linking by hand creates no second issue")
}

func TestMuseReconcileStopsOnAFailureWithoutKataText(t *testing.T) {
	for _, tc := range []struct {
		path, code string
		status     int
		exit       int
	}{
		{"/projects/resolve", "project_not_initialized", http.StatusNotFound, cli.ExitNotFound},
		{"/actions/close", "internal", http.StatusInternalServerError, cli.ExitInternal},
	} {
		t.Run(tc.code, func(t *testing.T) {
			m := newMuseTest(t)
			m.linked("item-1", "open", "")
			m.intercept(func(w http.ResponseWriter, r *http.Request) bool {
				if !strings.HasSuffix(r.URL.Path, tc.path) {
					return false
				}
				clitest.WriteJSON(w, tc.status, map[string]any{"error": map[string]any{
					"code": tc.code, "message": "Confidential title", "hint": "Confidential hint",
					"data": map[string]any{"title": "Confidential title"},
				}})
				return true
			})

			out, err := m.run(m.snapshot(museItem{ID: "item-1", Status: "completed", Title: "Linked"}), "--json")

			require.Error(t, err)
			assert.Empty(t, out)
			failure := clitest.RequireCLIError(t, err, tc.exit)
			assert.Equal(t, "daemon request failed: HTTP "+strconv.Itoa(tc.status)+" "+tc.code, failure.Message)
			assert.Empty(t, failure.Hint)
			assert.Empty(t, failure.Data)
		})
	}
}

func TestMuseReconcileKeepsDirectionWhenTheRecordIsLost(t *testing.T) {
	for _, tc := range []struct{ issue, seen, first, then, change string }{
		{issue: "open", seen: "active", first: "completed", then: "active", change: "reopened"},
		{issue: "closed", seen: "completed", first: "active", then: "completed", change: "closed"},
	} {
		t.Run(tc.change, func(t *testing.T) {
			m := newMuseTest(t)
			ref := m.linked("item-1", tc.issue, tc.seen)
			item := museItem{ID: "item-1", Status: tc.first, Title: "Linked"}
			direct := m.env
			var acted atomic.Bool
			m.intercept(func(w http.ResponseWriter, r *http.Request) bool {
				if strings.HasSuffix(r.URL.Path, "/actions/close") || strings.HasSuffix(r.URL.Path, "/actions/reopen") {
					acted.Store(true)
				}
				if !acted.Load() || !strings.HasSuffix(r.URL.Path, "/metadata") {
					return false
				}
				clitest.WriteJSON(w, http.StatusInternalServerError, map[string]any{"error": map[string]any{"code": "internal"}})
				return true
			})
			_, err := m.run(m.snapshot(item), "--json")
			require.Error(t, err)
			require.NotEqual(t, tc.issue, m.status(ref), "the close or reopen landed")
			m.env = direct
			item.Status = tc.then

			got := m.reconcile(item)

			assert.Empty(t, got.Ask)
			assert.Equal(t, []museRow{{ID: item.ID, Issue: "kata#" + ref, Change: tc.change}}, got.Applied)
			issue, meta := m.issue(ref)
			assert.Equal(t, tc.issue, issue.Status)
			assert.Equal(t, tc.then, meta["sync.muse.seen"])
		})
	}
}

func TestMuseReconcileLeavesAnIssueRelinkedDuringTheRun(t *testing.T) {
	for _, tc := range []struct{ before, issue, seen, item, wantSeen string }{
		{before: "/metadata", issue: "open", seen: "active", item: "completed", wantSeen: "active"},
		{before: "/actions/close", issue: "open", seen: "active", item: "completed", wantSeen: "changing"},
		{before: "/actions/reopen", issue: "closed", seen: "completed", item: "active", wantSeen: "changing"},
	} {
		t.Run(tc.before, func(t *testing.T) {
			m := newMuseTest(t)
			ref := m.linked("item-1", tc.issue, tc.seen)
			direct := m.env
			var relinked atomic.Bool
			m.intercept(func(_ http.ResponseWriter, r *http.Request) bool {
				if strings.HasSuffix(r.URL.Path, tc.before) && !relinked.Swap(true) {
					realdaemon.SetIssueMetadata(t, direct, m.pid, ref, "sync.muse.id", "item-2")
				}
				return false
			})

			got := m.reconcile(museItem{ID: "item-1", Status: tc.item, Title: "Linked"})

			assert.Equal(t, []museRow{{ID: "item-1", Issue: "kata#" + ref, Code: "revision_conflict"}}, got.Review)
			assert.Empty(t, got.Applied)
			m.env = direct
			issue, meta := m.issue(ref)
			assert.Equal(t, tc.issue, issue.Status)
			assert.Equal(t, tc.wantSeen, meta["sync.muse.seen"])
		})
	}
}

func TestMuseReconcileFindsMovedIssuesAndWorksWhileTheHubIsAway(t *testing.T) {
	m := newMuseTest(t)
	item := museItem{ID: "goal_000000000001", Status: "active", Title: "Book the venue"}
	created := m.reconcile(item)
	issue, _ := m.issue(created.Applied[0].Issue)
	events, err := m.env.DB.CreateProject(t.Context(), "events")
	require.NoError(t, err)
	_, err = m.env.DB.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{
		IssueID: issue.ID, FromProjectID: m.pid, ToProjectID: events.ID, IfMatchRev: issue.Revision, Actor: "tester",
	})
	require.NoError(t, err)
	item.Status = "completed"

	got := m.reconcile(item)

	require.Len(t, got.Applied, 1)
	assert.Equal(t, "closed", got.Applied[0].Change)
	assert.True(t, strings.HasPrefix(got.Applied[0].Issue, "events#"), got.Applied[0].Issue)
	assert.Equal(t, 1, m.issueCount())

	realdaemon.SeedLeaveSpoke(t, m.env, "spoke-project", realdaemon.FastFailCLIHubURL(t), 7)
	spokeItem := museItem{ID: "goal_000000000002", Status: "active", Title: "Order the chairs"}
	for _, want := range []string{"created", "closed"} {
		out, err := m.run(m.snapshot(item, spokeItem), "--json", "--project", "spoke-project")
		require.NoError(t, err)
		var spoke museResult
		require.NoError(t, json.Unmarshal([]byte(out), &spoke))
		require.Len(t, spoke.Applied, 1, out)
		assert.Equal(t, want, spoke.Applied[0].Change)
		assert.True(t, strings.HasPrefix(spoke.Applied[0].Issue, "spoke-project#"), out)
		spokeItem.Status = "completed"
	}
}

func TestMuseReconcileRefusesBadSnapshots(t *testing.T) {
	m := newMuseTest(t)
	at := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	ahead := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	item := `{"id":"goal_48a882ad00d0","status":"active","title":"Kata sync test A"}`
	for name, tc := range map[string]struct{ snapshot, want string }{
		"not JSON":       {`items`, "read snapshot"},
		"unknown field":  {`{"taken_at":"` + at + `","items":[{"id":"a","status":"active","title":"t","notes":"n"}]}`, "unknown field at /items/0/notes"},
		"no time":        {`{"items":[` + item + `]}`, "taken_at"},
		"time ahead":     {`{"taken_at":"` + ahead + `","items":[` + item + `]}`, "more than a minute in the future"},
		"no items":       {`{"taken_at":"` + at + `"}`, "items list"},
		"null items":     {`{"taken_at":"` + at + `","items":null}`, "items list"},
		"no title":       {`{"taken_at":"` + at + `","items":[` + item + `,{"id":"goal_1","status":"active"}]}`, "item goal_1: title"},
		"null title":     {`{"taken_at":"` + at + `","items":[` + item + `,{"id":"goal_2","status":"completed","title":null}]}`, "item goal_2: title"},
		"blank title":    {`{"taken_at":"` + at + `","items":[` + item + `,{"id":"goal_3","status":"active","title":" \t"}]}`, "item goal_3: title"},
		"blank id":       {`{"taken_at":"` + at + `","items":[{"id":" ","status":"active","title":"t"}]}`, "id"},
		"repeated id":    {`{"taken_at":"` + at + `","items":[` + item + `,` + item + `]}`, "goal_48a882ad00d0"},
		"status of Kata": {`{"taken_at":"` + at + `","items":[{"id":"a","status":"open","title":"t"}]}`, "active or completed"},
	} {
		_, err := m.run(writeMuseSnapshot(t, tc.snapshot), "--json")
		require.ErrorContains(t, err, tc.want, name)
		_ = clitest.RequireCLIError(t, err, cli.ExitValidation)
	}
	assert.Zero(t, m.issueCount())
	_, err := m.run(writeMuseSnapshot(t, `{"taken_at":"`+at+`","items":[]}`), "--json")
	require.NoError(t, err, "an empty list is valid")

	// The items Muse wrote when the capability was tried.
	out, err := m.run(writeMuseSnapshot(t, `{"taken_at":"`+at+`","items":[`+item+
		`,{"id":"goal_b0e1258e0b77","status":"completed","title":"Kata sync test B"}]}`), "--json")
	require.NoError(t, err)
	assert.Contains(t, out, `"change":"created"`)
}
