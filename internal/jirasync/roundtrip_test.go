package jirasync

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/issuesync"
)

type fakeJira struct {
	denied                                 bool
	resolutions                            string
	mu                                     sync.Mutex
	skew                                   time.Duration
	summary, site                          string
	deployment, project, category, updated string
	writes, creates, postCode, readCode    int
	lost, unavailable, unchanged           bool
	onRead                                 func()
	jql                                    string
}

func (f *fakeJira) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	issue := fmt.Sprintf(`{"id":"101","key":"ABC-1","fields":{"summary":%q,"description":"Description","creator":{"accountId":"creator"},"assignee":{"key":"worker"},"project":{"id":%q},"created":"2025-01-01T00:00:00Z","updated":%q,"status":{"id":%q,"statusCategory":{"key":%q}}}}`, f.summary, f.project, f.updated, map[string]string{"new": "1", "done": "2"}[f.category], f.category)
	switch r.URL.Path {
	case "/rest/api/2/serverInfo":
		fmt.Fprintf(w, `{"deploymentType":%q,"baseUrl":%q,"serverTime":%q}`, f.deployment, f.site, time.Now().Add(f.skew).Format(time.RFC3339Nano))
	case "/rest/api/2/project/100":
		if f.denied {
			w.WriteHeader(403)
			return
		}
		fmt.Fprint(w, `{"id":"100","key":"ABC"}`)
	case "/rest/api/2/project/100/statuses":
		fmt.Fprint(w, `[{"id":"10","statuses":[{"id":"38","name":"42","statusCategory":{"key":"done"}},{"id":"37","name":"42","statusCategory":{"key":"done"}},{"id":"42","name":"Done","statusCategory":{"key":"done"}}]}]`)
	case "/rest/api/2/search", "/rest/api/2/search/jql":
		if f.denied {
			fmt.Fprint(w, `{"issues":[],"isLast":true}`)
			return
		}
		var body struct{ JQL string }
		if json.NewDecoder(r.Body).Decode(&body) != nil || (f.deployment == "Cloud") != (r.URL.Path == "/rest/api/2/search/jql") {
			w.WriteHeader(400)
			return
		}
		f.jql = body.JQL
		fmt.Fprintf(w, `{"issues":[%s],"startAt":0,"maxResults":100,"total":1,"isLast":true}`, issue)
	case "/rest/api/2/issue":
		f.creates++
		var body struct {
			Fields struct {
				IssueType, Project   option
				Summary, Description string
			}
		}
		if json.NewDecoder(r.Body).Decode(&body) != nil || body.Fields.IssueType.ID != "10" || body.Fields.Project.ID != "100" || body.Fields.Summary != "Native" || body.Fields.Description != "Body" {
			w.WriteHeader(400)
			return
		}
		if f.postCode != 0 {
			w.WriteHeader(f.postCode)
			return
		}
		w.WriteHeader(201)
		fmt.Fprint(w, `{"id":"101","key":"ABC-1"}`)
	case "/rest/api/2/issue/101", "/rest/api/2/issue/ABC-1":
		if f.onRead != nil {
			f.onRead()
		}
		if f.readCode != 0 {
			w.WriteHeader(f.readCode)
			return
		}
		fmt.Fprint(w, issue)
	case "/rest/api/2/issue/101/transitions":
		if r.Method == "GET" {
			if f.unavailable {
				fmt.Fprint(w, `{"transitions":[]}`)
				return
			}
			if r.URL.Query().Get("expand") != "transitions.fields" {
				w.WriteHeader(400)
				return
			}
			choices := f.resolutions
			if choices == "" {
				choices = `[{"id":"43","name":"Duplicate"},{"id":"42","name":"Fixed"}]`
			}
			fmt.Fprintf(w, `{"transitions":[
 {"id":"7","to":{"id":"3","statusCategory":{"key":"indeterminate"}}},
 {"id":"8","to":{"id":"1","statusCategory":{"key":"new"}}},
 {"id":"9","to":{"id":"2","statusCategory":{"key":"done"}},"fields":{"optional":{"allowedValues":["x"]},"resolution":{"required":true,"allowedValues":%s}}}]}`, choices)
			return
		}
		f.writes++
		if f.postCode != 0 {
			w.Header().Set("Retry-After", "17")
			w.WriteHeader(f.postCode)
			return
		}
		var payload struct {
			Transition option
			Fields     struct{ Resolution option }
		}
		if json.NewDecoder(r.Body).Decode(&payload) != nil {
			w.WriteHeader(400)
			return
		}
		switch payload.Transition.ID {
		case "8":
			f.category = "new"
		case "9":
			if payload.Fields.Resolution.ID != "42" {
				w.WriteHeader(400)
				return
			}
			f.category = "done"
		default:
			w.WriteHeader(400)
			return
		}
		if f.unchanged {
			f.category = "new"
		}
		f.updated = time.Now().UTC().Format(time.RFC3339Nano)
		if f.lost {
			panic(http.ErrAbortHandler)
		}
		w.WriteHeader(204)
	default:
		http.NotFound(w, r)
	}
}

func fixture(t *testing.T, deployment string) (*fakeJira, *sqlitestore.Store, db.IssueSyncBinding, *Client) {
	t.Helper()
	t.Setenv("KATA_HOME", t.TempDir())
	f := &fakeJira{deployment: deployment, summary: "Summary", site: "https://jira.example/context", project: "100", category: "new", updated: time.Now().UTC().Format(time.RFC3339Nano)}
	server := httptest.NewServer(f)
	t.Cleanup(server.Close)
	client, err := NewClient(config.JiraSyncConfig{BaseURL: server.URL}, func(name string) (string, bool) { return "fixture", name == "KATA_JIRA_TOKEN" })
	require.NoError(t, err)
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "test.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	p, err := store.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	cfg := Config{BaseURL: server.URL, ProjectID: "100", IssueTypeID: "10", Resolution: "42", TitlePrefix: true, StatusSync: "two-way", Since: "2025-01-02"}
	raw, err := EncodeConfig(cfg)
	require.NoError(t, err)
	b, err := store.UpsertIssueSyncBinding(t.Context(), db.UpsertIssueSyncBindingParams{ProjectID: p.ID, Provider: "jira", SourceKey: cfg.SourceKey(), RemoteID: "100", DisplayName: "Example", Config: raw, IntervalSeconds: 300})
	require.NoError(t, err)
	return f, store, b, client
}

func TestJiraStatusRoundTrip(t *testing.T) {
	for _, deployment := range []string{"Cloud", "Data Center"} {
		t.Run(deployment, func(t *testing.T) {
			ctx := t.Context()
			f, store, b, client := fixture(t, deployment)
			runner := NewRunner(issuesync.RunnerConfig{Store: store}, client)
			run := func() { _, err := runner.RunOnce(ctx, b.ID); require.NoError(t, err) }
			run()
			require.Contains(t, f.jql, "updated >=")
			m, err := store.ImportMappingBySource(ctx, b.ProjectID, b.SourceKey, "issue", "issue:101")
			require.NoError(t, err)
			i, err := store.IssueByID(ctx, *m.IssueID)
			require.NoError(t, err)
			require.Equal(t, "[Jira ABC-1] Summary", i.Title)
			require.Contains(t, i.Body, "https://jira.example/context/browse/ABC-1")
			require.Equal(t, "jira:creator", i.Author)
			require.Equal(t, "jira:worker", *i.Owner)
			_, _, _, err = store.CloseIssueWithEvents(ctx, i.ID, "done", "worker", "Completed task", nil)
			require.NoError(t, err)
			run()
			require.Equal(t, "done", f.category)
			require.Regexp(t, `updated >= [0-9]+ ORDER BY id ASC`, f.jql)
			pending, err := store.CountPendingIssueStatuses(ctx, b.ID)
			require.NoError(t, err)
			require.Zero(t, pending)
			_, _, _, err = store.ReopenIssue(ctx, i.ID, "worker")
			require.NoError(t, err)
			run()
			require.Equal(t, "new", f.category)
			require.Equal(t, 2, f.writes)
			pending, err = store.CountPendingIssueStatuses(ctx, b.ID)
			require.NoError(t, err)
			require.Zero(t, pending)
		})
	}
}

func TestJiraPublishRoundTrip(t *testing.T) {
	for _, code := range []int{201, 400, 401, 403, 429, 503} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			ctx := t.Context()
			f, store, b, client := fixture(t, "Cloud")
			native, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: b.ProjectID, Title: "Native", Body: "Body", Author: "worker"})
			require.NoError(t, err)
			now := time.Now()
			pub := issuesync.NewPublisher(issuesync.PublisherConfig{Clock: func() time.Time { return now }, Store: store, Adapter: &Adapter{Client: client}})
			req := issuesync.PublishRequest{ProjectID: b.ProjectID, IssueID: native.ID, Actor: "worker", Provider: "jira"}
			if code != 201 {
				f.postCode = code
			}
			_, err = pub.Publish(ctx, req)
			if code != 201 {
				require.Error(t, err)
				if code < 500 {
					var failure *issuesync.PublishError
					require.ErrorAs(t, err, &failure)
					require.Equal(t, map[int]string{400: "publication_jira_create_invalid", 401: "publication_write_permission_required", 403: "publication_write_permission_required", 429: "publication_not_dispatched"}[code], failure.Code)
				}
				pending, err := store.PendingIssuePublication(ctx, b.ProjectID)
				require.NoError(t, err)
				if code < 500 {
					require.Nil(t, pending)
					return
				}
				require.NotNil(t, pending)
				now = now.Add(time.Hour)
				req.Adopt = "ABC-1"
				_, err = pub.Publish(ctx, req)
				require.NoError(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, 1, f.creates)
			runner := NewRunner(issuesync.RunnerConfig{Store: store}, client)
			result, err := runner.RunOnce(ctx, b.ID)
			require.NoError(t, err)
			require.Zero(t, result.Import.Created)
			m, err := store.ImportMappingBySource(ctx, b.ProjectID, b.SourceKey, "issue", "issue:101")
			require.NoError(t, err)
			require.Equal(t, native.ID, *m.IssueID)
		})
	}
}

func TestJiraPublishSavesIDBeforeReadback(t *testing.T) {
	ctx := t.Context()
	f, store, b, client := fixture(t, "Cloud")
	native, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: b.ProjectID, Title: "Native", Body: "Body", Author: "worker"})
	require.NoError(t, err)
	pub := issuesync.NewPublisher(issuesync.PublisherConfig{Store: store, Adapter: &Adapter{Client: client}})
	req := issuesync.PublishRequest{ProjectID: b.ProjectID, IssueID: native.ID, Actor: "worker", Provider: "jira"}
	f.readCode = 503
	f.onRead = func() {
		pending, err := store.PendingIssuePublication(ctx, b.ProjectID)
		if err != nil || pending == nil || pending.Remote == nil || pending.Remote.ExternalID != "issue:101" {
			t.Error("Jira ID not saved before readback")
		}
	}
	_, err = pub.Publish(ctx, req)
	require.Error(t, err)
	f.readCode = 0
	result, err := pub.Publish(ctx, req)
	require.NoError(t, err)
	require.Equal(t, "recovered", result.Result)
	require.Equal(t, 1, f.creates)
}

func TestResolveStatusOverride(t *testing.T) {
	_, _, _, client := fixture(t, "Cloud")
	cfg := Config{ProjectID: "100", ClosedStatusID: "42"}
	got, err := client.ResolveOptions(t.Context(), cfg, nil)
	require.NoError(t, err)
	require.Equal(t, cfg, got)
	got, err = client.ResolveOptions(t.Context(), cfg, map[string]string{"closed_status": "42"})
	require.NoError(t, err)
	require.Equal(t, cfg, got)
}

func TestJiraInternalSite(t *testing.T) {
	f, store, b, client := fixture(t, "Data Center")
	f.site = "http://jira.example"
	_, err := NewRunner(issuesync.RunnerConfig{Store: store}, client).RunOnce(t.Context(), b.ID)
	require.NoError(t, err)
}

func TestJiraClockSkew(t *testing.T) {
	for _, skew := range []time.Duration{-10 * time.Minute, 10 * time.Minute} {
		t.Run(skew.String(), func(t *testing.T) {
			ctx := t.Context()
			f, store, b, client := fixture(t, "Cloud")
			f.skew = skew
			f.updated = time.Now().Add(skew - time.Minute).Format(time.RFC3339Nano)
			runner := NewRunner(issuesync.RunnerConfig{Store: store}, client)
			_, err := runner.RunOnce(ctx, b.ID)
			require.NoError(t, err)
			saved, err := store.IssueSyncBindingByID(ctx, b.ID)
			require.NoError(t, err)
			f.summary = "Changed"
			f.updated = time.Now().Add(skew).Format(time.RFC3339Nano)
			_, err = runner.RunOnce(ctx, b.ID)
			require.NoError(t, err)
			m, err := store.ImportMappingBySource(ctx, b.ProjectID, b.SourceKey, "issue", "issue:101")
			require.NoError(t, err)
			issue, err := store.IssueByID(ctx, *m.IssueID)
			require.NoError(t, err)
			require.Equal(t, "[Jira ABC-1] Changed", issue.Title)
			var bound int64
			_, err = fmt.Sscanf(f.jql, "project = 100 AND updated >= %d ORDER BY id ASC", &bound)
			require.NoError(t, err)
			require.WithinDuration(t, saved.LastCursorAt.Add(skew-2*time.Minute), time.UnixMilli(bound), 3*time.Second)
		})
	}
}

func TestJiraUnreadableProject(t *testing.T) {
	f, _, b, c := fixture(t, "Cloud")
	f.denied = true
	_, err := (&Adapter{Client: c}).Prepare(t.Context(), b, time.Now())
	require.Error(t, err)
}

func TestJiraResolution(t *testing.T) {
	f, _, b, c := fixture(t, "Cloud")
	s, err := (&Adapter{Client: c}).session(b)
	require.NoError(t, err)
	s.cfg.Resolution = ""
	m := db.IssueStatusMapping{Mapping: db.ImportMapping{ExternalID: "issue:101"}}
	write := func() error {
		_, err := s.WriteStatus(t.Context(), m, "closed", func() error { return nil })
		return err
	}
	require.ErrorContains(t, write(), "--resolution")
	require.Zero(t, f.writes)
	s.cfg.Resolution = "Fixed"
	require.NoError(t, write())
	require.Equal(t, 1, f.writes)
	f.category = "new"
	f.resolutions = `[{"id":"42"}]`
	s.cfg.Resolution = ""
	require.NoError(t, write())
	require.Equal(t, 2, f.writes)
}
