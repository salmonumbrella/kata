package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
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
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
	kataclient "go.kenn.io/kata/pkg/client"
)

func TestMoveBatchUnknownStopsNewRowsAndFinishesInflight(t *testing.T) {
	env, _, source, target, first := setupMoveCLIProjects(t)
	second, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: source.ID, Title: "second", Author: "tester"})
	require.NoError(t, err)
	third, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: source.ID, Title: "third", Author: "tester"})
	require.NoError(t, err)
	started := make(chan struct{})
	release := make(chan struct{})
	upstream, err := url.Parse(env.URL)
	require.NoError(t, err)
	proxy := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) {
		r.SetURL(upstream)
	}, ModifyResponse: func(r *http.Response) error {
		if strings.HasSuffix(r.Request.URL.Path, "/actions/move") && strings.Contains(r.Request.URL.Path, first.ShortID) {
			_ = r.Body.Close()
			r.StatusCode = http.StatusRequestTimeout
			r.Body = io.NopCloser(strings.NewReader("gateway timeout"))
			r.ContentLength = -1
			r.Header.Del("Content-Length")
		}
		return nil
	}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/actions/move") && strings.Contains(r.URL.Path, second.ShortID) {
			close(started)
			<-release
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	baseURL := server.URL
	a := daemonAPI{ctx: t.Context(), baseURL: baseURL, client: http.DefaultClient}
	client, err := kataclient.NewWithHTTPClient(baseURL, a.client)
	require.NoError(t, err)
	projects, err := loadProjectRefs(a)
	require.NoError(t, err)
	var halt atomic.Bool
	row := func(shortID string) moveBatchRow {
		return moveBatchRow{Ref: source.Name + "#" + shortID, Target: target.Name}
	}
	inflight := moveBatchResult{Result: "unattempted"}
	unknown := moveBatchResult{Result: "unattempted"}
	next := moveBatchResult{Result: "unattempted"}
	preparedSecond := resolveMoveBatchOne(a, client, projects, flags.Project, nil, row(second.ShortID), &inflight, &halt)
	preparedFirst := resolveMoveBatchOne(a, client, projects, flags.Project, nil, row(first.ShortID), &unknown, &halt)
	preparedThird := resolveMoveBatchOne(a, client, projects, flags.Project, nil, row(third.ShortID), &next, &halt)
	require.NotNil(t, preparedSecond)
	require.NotNil(t, preparedFirst)
	require.NotNil(t, preparedThird)
	ready := make(chan struct{}, 5)
	var scheduledAfterHalt atomic.Int32
	done := make(chan struct{})
	go func() {
		defer close(done)
		runMoveBatchJobs(a, &halt, 8, func(i int) {
			switch i {
			case 0:
				for range 5 {
					<-ready
				}
				<-started
				moveBatchOne(a, client, preparedFirst, &unknown, "tester", true, &halt)
				close(release)
			case 1:
				ready <- struct{}{}
				moveBatchOne(a, client, preparedSecond, &inflight, "tester", true, &halt)
			case 2, 3, 4, 5:
				ready <- struct{}{}
				<-release
			case 7:
				scheduledAfterHalt.Add(1)
				moveBatchOne(a, client, preparedThird, &next, "tester", true, &halt)
			}
		})
	}()
	<-done
	require.Zero(t, scheduledAfterHalt.Load())
	require.Equal(t, "unknown", unknown.Result)
	require.Equal(t, "unattempted", next.Result)
	require.Equal(t, "moved", inflight.Result)
	stored, err := env.DB.IssueByID(t.Context(), first.ID)
	require.NoError(t, err)
	require.Equal(t, target.ID, stored.ProjectID)
	stored, err = env.DB.IssueByID(t.Context(), third.ID)
	require.NoError(t, err)
	require.Equal(t, source.ID, stored.ProjectID)
}

func TestMoveBatchMovesOnlyListedIssues(t *testing.T) {
	for _, bound := range []bool{false, true} {
		t.Run(strconv.FormatBool(bound), func(t *testing.T) {
			env, dir, source, target, first := setupMoveCLIProjects(t)
			child, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: source.ID, Title: "child", Author: "tester", Links: []db.InitialLink{{Type: "parent", ToNumber: first.ID}}})
			require.NoError(t, err)
			second, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: source.ID, Title: "second", Author: "tester"})
			require.NoError(t, err)
			args := []string{"--workspace", dir}
			firstRef := first.UID
			if bound {
				dir = t.TempDir()
				args[1] = dir
				require.NoError(t, os.WriteFile(filepath.Join(dir, ".kata.toml"), []byte("version = 1\n[project]\nname = \"source-project\"\n"), 0600))
				_, err = env.DB.AttachAlias(t.Context(), source.ID, "local://"+dir, "local")
				require.NoError(t, err)
				firstRef = first.ShortID
			} else {
				args = append(args, "--project", source.Name)
			}
			args = append(args, "move", firstRef, second.ShortID, target.Name, "--json")
			out, stderr, err := executeRootCapture(t, contextWithBaseURL(t.Context(), env.URL), args...)
			require.NoError(t, err, "stdout: %s\nstderr: %s", out, stderr)
			require.Contains(t, out, `"moved":2`)
			for _, issue := range []db.Issue{first, second} {
				stored, err := env.DB.IssueByID(t.Context(), issue.ID)
				require.NoError(t, err)
				require.Equal(t, target.ID, stored.ProjectID)
			}
			stored, err := env.DB.IssueByID(t.Context(), child.ID)
			require.NoError(t, err)
			require.Equal(t, source.ID, stored.ProjectID)
		})
	}
}

func TestMoveBatchCancelMarksOnlyDispatchedMovesUnknown(t *testing.T) {
	env, dir, source, target, first := setupMoveCLIProjects(t)
	refs := []string{first.UID}
	for range 11 {
		issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: source.ID, Title: "issue", Author: "tester"})
		require.NoError(t, err)
		refs = append(refs, issue.UID)
	}
	started := make(chan struct{}, 12)
	release := make(chan struct{})
	baseURL := interceptingProxy(t, env, func(_ http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/actions/move") {
			started <- struct{}{}
			<-release
			return true
		}
		return false
	})
	ctx, cancel := context.WithCancel(contextWithBaseURL(t.Context(), baseURL))
	defer cancel()
	done := make(chan struct{})
	go func() {
		select {
		case <-started:
			cancel()
		case <-done:
		}
	}()
	path := filepath.Join(t.TempDir(), "refs")
	require.NoError(t, os.WriteFile(path, []byte(strings.Join(refs, "\n")), 0600))
	out, _, err := executeRootCapture(t, ctx, "--workspace", dir, "move", target.Name, "--refs-from", path, "--json")
	close(done)
	close(release)
	require.Error(t, err)
	var reply struct {
		Results []moveBatchResult `json:"results"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &reply))
	require.Len(t, reply.Results, len(refs))
	var unknown, unattempted int
	for _, r := range reply.Results {
		switch r.Result {
		case "unknown":
			unknown++
		case "unattempted":
			unattempted++
			require.Equal(t, "not sent; safe to rerun", r.Hint)
		default:
			t.Fatalf("unexpected result: %+v", r)
		}
	}
	require.Positive(t, unknown)
	require.Positive(t, unattempted)
}

func TestMoveBatchFileParsingLimit(t *testing.T) {
	rows, err := parseRefsFrom(strings.NewReader("\ufeffsource#abc4\nsource#def5\tother\n"), "target")
	require.NoError(t, err)
	require.Equal(t, []moveBatchRow{{Ref: "source#abc4", Target: "target"}, {Ref: "source#def5", Target: "other"}}, rows)
	input := strings.Repeat("source#abc4\n", 5001) + strings.Repeat("x", 100000)
	reader := strings.NewReader(input)
	_, err = parseRefsFrom(reader, "target")
	require.ErrorContains(t, err, "at most 5000 items")
	require.Less(t, len(input)-reader.Len(), len(input)/2)
}

func TestMoveBatchGatewayAndResponseOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"lost response", 0, ""},
		{"gateway envelope", 500, `{"error":{"code":"unavailable","message":"try later"}}`},
		{"malformed success", 200, `<html>gateway</html>`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, dir, source, target, issue := setupMoveCLIProjects(t)
			body := tc.body
			upstream, err := url.Parse(env.URL)
			require.NoError(t, err)
			var comments atomic.Int32
			proxy := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) {
				if strings.HasSuffix(r.In.URL.Path, "/comments") {
					comments.Add(1)
				}
				r.SetURL(upstream)
			}, ModifyResponse: func(r *http.Response) error {
				if strings.HasSuffix(r.Request.URL.Path, "/actions/move") {
					if tc.status == 0 {
						return fmt.Errorf("drop response")
					}
					_ = r.Body.Close()
					r.StatusCode = tc.status
					r.Body = io.NopCloser(strings.NewReader(body))
					r.ContentLength = int64(len(body))
					r.Header.Set("Content-Length", strconv.Itoa(len(body)))
				}
				return nil
			}, ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
				if c, _, err := w.(http.Hijacker).Hijack(); err == nil {
					_ = c.Close()
				}
			}}
			server := httptest.NewServer(proxy)
			t.Cleanup(server.Close)
			path := filepath.Join(t.TempDir(), "refs")
			require.NoError(t, os.WriteFile(path, []byte(source.Name+"#"+issue.ShortID+"\n"), 0600))
			out, _, moveErr := executeRootCapture(t, contextWithBaseURL(t.Context(), server.URL), "--workspace", dir, "move", target.Name, "--refs-from", path, "--comment", "moved", "--json")
			var reply struct {
				Results []moveBatchResult `json:"results"`
			}
			require.NoError(t, json.Unmarshal([]byte(out), &reply))
			require.Len(t, reply.Results, 1)
			stored, err := env.DB.IssueByID(t.Context(), issue.ID)
			require.NoError(t, err)
			require.Equal(t, target.ID, stored.ProjectID)
			require.NoError(t, moveErr)
			row := reply.Results[0]
			require.Equal(t, "moved", row.Result)
			require.Equal(t, issue.UID, row.UID)
			require.Equal(t, target.Name+"#"+stored.ShortID, row.To)
			require.Zero(t, row.EventID)
			require.Empty(t, row.Hint)
			require.Equal(t, "sent", row.Comment)
			require.EqualValues(t, 1, comments.Load())
		})
	}
}

func TestMoveBatchNumericSourceName(t *testing.T) {
	env, dir, source, target, issue := setupMoveCLIProjects(t)
	source, err := env.DB.RenameProject(t.Context(), source.ID, strconv.FormatInt(target.ID, 10))
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "refs")
	require.NoError(t, os.WriteFile(path, []byte(source.Name+"#"+issue.ShortID+"\n"), 0600))
	out, _, err := executeRootCapture(t, contextWithBaseURL(t.Context(), env.URL), "--workspace", dir, "move", target.Name, "--refs-from", path, "--json")
	require.NoError(t, err, out)
	stored, err := env.DB.IssueByID(t.Context(), issue.ID)
	require.NoError(t, err)
	require.Equal(t, target.ID, stored.ProjectID)
}

func TestMoveBatchDuplicateUIDAndLookupOutage(t *testing.T) {
	for _, scenario := range []string{"duplicate", "conflict", "transport", "timeout", "projects timeout", "version timeout", "workspace timeout"} {
		t.Run(scenario, func(t *testing.T) {
			env, dir, source, target, issue := setupMoveCLIProjects(t)
			other, err := env.DB.CreateProject(t.Context(), "other-project")
			require.NoError(t, err)
			if strings.HasSuffix(scenario, "timeout") {
				t.Setenv("KATA_HTTP_TIMEOUT", "500ms")
			}
			secondTarget := target.Name
			if scenario != "duplicate" {
				secondTarget = other.Name
			}
			var posts atomic.Int32
			baseURL := interceptingProxy(t, env, func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path == "/api/v1/issues/"+issue.UID && scenario == "timeout" ||
					r.URL.Path == "/api/v1/projects" && scenario == "projects timeout" ||
					r.URL.Path == "/api/v1/health" && scenario == "version timeout" ||
					r.URL.Path == "/api/v1/projects/resolve" && scenario == "workspace timeout" {
					// The server notices a client giving up only after the body is read.
					_, err := io.Copy(io.Discard, r.Body)
					assert.NoError(t, err)
					<-r.Context().Done()
					return true
				}
				if r.URL.Path == "/api/v1/issues/"+issue.UID && scenario == "transport" {
					c, _, err := w.(http.Hijacker).Hijack()
					if err == nil {
						_ = c.Close()
					}
					return true
				}
				if strings.HasSuffix(r.URL.Path, "/actions/move") {
					posts.Add(1)
				}
				return false
			})
			path := filepath.Join(t.TempDir(), "refs")
			first, second := issue.UID, source.Name+"#"+issue.ShortID
			if scenario == "workspace timeout" {
				first, second = issue.ShortID, issue.ShortID
			}
			input := first + "\t" + target.Name + "\n" + second + "\t" + secondTarget + "\n"
			require.NoError(t, os.WriteFile(path, []byte(input), 0600))
			out, _, err := executeRootCapture(t, contextWithBaseURL(t.Context(), baseURL), "--workspace", dir, "move", "--refs-from", path, "--json")
			require.Error(t, err)
			var reply struct {
				Results []moveBatchResult `json:"results"`
			}
			require.NoError(t, json.Unmarshal([]byte(out), &reply))
			require.Len(t, reply.Results, 2)
			stored, err := env.DB.IssueByID(t.Context(), issue.ID)
			require.NoError(t, err)
			switch scenario {
			case "projects timeout", "version timeout":
				require.Zero(t, posts.Load())
				for _, row := range reply.Results {
					require.Equal(t, "unattempted", row.Result)
					require.Contains(t, row.Hint, "KATA_HTTP_TIMEOUT")
				}
			case "workspace timeout":
				require.Zero(t, posts.Load())
				for _, row := range reply.Results {
					require.Equal(t, "refused", row.Result)
					require.Equal(t, "invalid_ref", row.Code)
					require.Equal(t, moveBatchTimeoutAdvice, row.Hint)
				}
			case "transport", "timeout":
				require.Zero(t, posts.Load())
				require.Equal(t, source.ID, stored.ProjectID)
				require.Equal(t, "unattempted", reply.Results[0].Result)
				require.NotEmpty(t, reply.Results[0].Message)
				require.Contains(t, reply.Results[0].Hint, "not sent; safe to rerun")
				require.Equal(t, scenario == "timeout", strings.Contains(reply.Results[0].Hint, "KATA_HTTP_TIMEOUT"))
				require.Equal(t, "unattempted", reply.Results[1].Result)
			case "conflict":
				require.Zero(t, posts.Load())
				require.Equal(t, source.ID, stored.ProjectID)
				require.Equal(t, "refused", reply.Results[0].Result)
				require.Equal(t, "refused", reply.Results[1].Result)
			default:
				require.EqualValues(t, 1, posts.Load())
				require.Equal(t, target.ID, stored.ProjectID)
				require.Equal(t, "moved", reply.Results[0].Result)
				require.Equal(t, "refused", reply.Results[1].Result)
			}
		})
	}
}

func TestMoveBatchCommentFailureVisibleInRowAndQuiet(t *testing.T) {
	for _, mode := range []string{"json", "quiet", "timeout"} {
		t.Run(mode, func(t *testing.T) {
			quiet := mode == "quiet"
			if mode == "timeout" {
				t.Setenv("KATA_HTTP_TIMEOUT", "500ms")
			}
			env, dir, _, target, issue := setupMoveCLIProjects(t)
			var key atomic.Value
			baseURL := interceptingProxy(t, env, func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/comments") {
					key.Store(r.Header.Get("Idempotency-Key"))
					if mode == "timeout" {
						_, _ = io.Copy(io.Discard, r.Body)
						<-r.Context().Done()
						return true
					}
					http.Error(w, "unavailable", http.StatusInternalServerError)
					return true
				}
				return false
			})
			path := filepath.Join(t.TempDir(), "refs")
			require.NoError(t, os.WriteFile(path, []byte(issue.UID+"\n"), 0600))
			args := []string{"--workspace", dir, "--as", "test-actor", "move", strconv.FormatInt(target.ID, 10), "--refs-from", path, "--comment", "routed", "--teammate", "test-teammate"}
			if quiet {
				args = append(args, "--quiet")
			} else {
				args = append(args, "--json")
			}
			out, stderr, err := executeRootCapture(t, contextWithBaseURL(t.Context(), baseURL), args...)
			require.Error(t, err)
			commentKey, _ := key.Load().(string)
			require.NotEmpty(t, commentKey)
			retry := "kata comment " + issue.UID + " --project " + strconv.FormatInt(target.ID, 10) + " --body ... --idempotency-key " + shellQuote(commentKey) + " --workspace " + shellQuote(dir) + " --as test-actor --teammate test-teammate"
			if quiet {
				require.Contains(t, stderr, retry)
			} else {
				var reply struct {
					Results []moveBatchResult `json:"results"`
				}
				require.NoError(t, json.Unmarshal([]byte(out), &reply))
				require.Equal(t, "moved", reply.Results[0].Result)
				require.Equal(t, "failed", reply.Results[0].Comment)
				require.Contains(t, reply.Results[0].Message, "comment")
				require.Contains(t, reply.Results[0].Hint, retry)
				if mode == "timeout" {
					before, after, _ := strings.Cut(reply.Results[0].Hint, retry)
					require.Contains(t, before, "KATA_HTTP_TIMEOUT")
					require.Empty(t, after)
					require.ErrorContains(t, err, reply.Results[0].Hint)
				}
			}
		})
	}
}

func TestMoveBatchCommentsRunWithBoundedConcurrency(t *testing.T) {
	run := func(t *testing.T, timedOut bool, want int) {
		synctest.Test(t, func(t *testing.T) {
			release := make(chan struct{})
			requests := make(chan *http.Request, 8)
			bodies := make(chan string, 8)
			client := &http.Client{Transport: runtimeNotionRoundTripper(func(r *http.Request) (*http.Response, error) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					return nil, err
				}
				requests <- r
				bodies <- string(body)
				<-release
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{}`)), Request: r}, nil
			})}
			results := make([]moveBatchResult, 8)
			for i := range results {
				results[i] = moveBatchResult{Result: "moved", UID: fmt.Sprintf("issue-%d", i), TargetID: 42}
			}
			results[7].timedOut = timedOut
			done := make(chan error, 1)
			go func() {
				done <- postMoveBatchComments(newMoveCmd(), daemonAPI{ctx: t.Context(), baseURL: "http://daemon.example", client: client}, results, "tester", "moved", "")
			}()
			synctest.Wait()
			if got := len(requests); got != want {
				t.Errorf("comments in flight = %d, want %d", got, want)
			}
			close(release)
			require.NoError(t, <-done)
			require.Len(t, requests, 8)
			seen := make(map[string]bool)
			for range results {
				r := <-requests
				require.Equal(t, http.MethodPost, r.Method)
				seen[r.URL.Path] = true
				require.JSONEq(t, `{"actor":"tester","body":"moved"}`, <-bodies)
			}
			for i := range results {
				require.True(t, seen[fmt.Sprintf("/api/v1/projects/42/issues/issue-%d/comments", i)])
			}
		})
	}
	t.Run("healthy", func(t *testing.T) { run(t, false, 6) })
	t.Run("after move timeout", func(t *testing.T) { run(t, true, 1) })
}

func TestMoveBatchInvalidDefaultTargetWithRowOverrides(t *testing.T) {
	env, dir, _, target, issue := setupMoveCLIProjects(t)
	path := filepath.Join(t.TempDir(), "refs")
	require.NoError(t, os.WriteFile(path, []byte(issue.UID+"\t"+target.Name+"\n"), 0600))
	_, _, err := executeRootCapture(t, contextWithBaseURL(t.Context(), env.URL), "--workspace", dir, "move", "missing-project", "--refs-from", path, "--json")
	require.NoError(t, err)
	stored, err := env.DB.IssueByID(t.Context(), issue.ID)
	require.NoError(t, err)
	require.Equal(t, target.ID, stored.ProjectID)
}

func TestMoveBatchBareRefFollowsWorkspaceAlias(t *testing.T) {
	for _, change := range []string{"rename", "merge"} {
		t.Run(change, func(t *testing.T) {
			env := testenv.New(t)
			dir, pid := initLocalBoundWorkspace(t, env, "old-project")
			issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: pid, Title: "Example task", Author: "tester"})
			require.NoError(t, err)
			if change == "rename" {
				_, err = env.DB.RenameProject(t.Context(), pid, "current-project")
				require.NoError(t, err)
				_, err = env.DB.CreateProject(t.Context(), "old-project")
			} else {
				var project db.Project
				project, err = env.DB.CreateProject(t.Context(), "current-project")
				require.NoError(t, err)
				_, err = env.DB.MergeProjects(t.Context(), db.MergeProjectsParams{SourceProjectID: pid, TargetProjectID: project.ID})
			}
			require.NoError(t, err)
			target, err := env.DB.CreateProject(t.Context(), "target-project")
			require.NoError(t, err)
			path := filepath.Join(t.TempDir(), "refs")
			require.NoError(t, os.WriteFile(path, []byte(issue.ShortID+"\n"), 0600))
			_, _, err = executeRootCapture(t, contextWithBaseURL(t.Context(), env.URL), "--workspace", dir, "move", target.Name, "--refs-from", path, "--json")
			require.NoError(t, err)
			stored, err := env.DB.IssueByID(t.Context(), issue.ID)
			require.NoError(t, err)
			require.Equal(t, target.ID, stored.ProjectID)
		})
	}
}

func TestMoveBatchRefusalOutputModes(t *testing.T) {
	for _, mode := range []string{"json", "agent", "quiet", "quiet-all-moved", "write-error", "unsent", "unsent-cancelled", "unsent-write-error"} {
		t.Run(mode, func(t *testing.T) {
			env, dir, source, target, issue := setupMoveCLIProjects(t)
			path := filepath.Join(t.TempDir(), "refs")
			input := issue.UID + "\ninvalid\n"
			if mode == "quiet-all-moved" || strings.HasPrefix(mode, "unsent") {
				input = issue.UID + "\n"
			}
			require.NoError(t, os.WriteFile(path, []byte(input), 0600))
			args := []string{"--workspace", dir, "move", target.Name, "--refs-from", path}
			baseURL := env.URL
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var moves atomic.Int32
			if strings.HasPrefix(mode, "unsent") {
				baseURL = interceptingProxy(t, env, func(w http.ResponseWriter, r *http.Request) bool {
					if r.URL.Path == "/api/v1/issues/"+issue.UID {
						if mode == "unsent-cancelled" {
							cancel()
						}
						http.Error(w, "unavailable", http.StatusServiceUnavailable)
						return true
					}
					if strings.HasSuffix(r.URL.Path, "/actions/move") {
						moves.Add(1)
					}
					return false
				})
			}
			if mode == "write-error" || mode == "unsent-write-error" {
				resetFlags(t)
				cmd := newRootCmd()
				cmd.SetOut(cliSearchErrorWriter{})
				cmd.SetArgs(args)
				err := cmd.ExecuteContext(contextWithBaseURL(t.Context(), baseURL))
				require.ErrorIs(t, err, errCLISearchWrite)
				var stderr bytes.Buffer
				emitRootError(&stderr, cmd, args, err, runEEntered)
				if mode == "unsent-write-error" {
					require.Equal(t, ExitDaemonUnavail, exitCodeForErr(err, true))
					require.Contains(t, stderr.String(), "1 rows not attempted")
				} else {
					require.Contains(t, stderr.String(), errCLISearchWrite.Error())
				}
				return
			}
			if mode == "unsent" || mode == "unsent-cancelled" {
				out, stderr, err := executeRootCapture(t, contextWithBaseURL(ctx, baseURL), args...)
				require.Error(t, err)
				require.Equal(t, ExitDaemonUnavail, exitCodeForErr(err, true))
				require.Contains(t, out, "0 unknown, 1 unattempted")
				if mode == "unsent-cancelled" {
					require.Contains(t, stderr, "batch move cancelled")
				}
				require.Zero(t, moves.Load())
				stored, err := env.DB.IssueByID(t.Context(), issue.ID)
				require.NoError(t, err)
				require.Equal(t, source.ID, stored.ProjectID)
				require.NotContains(t, stderr, "1 rows not attempted")
				return
			}
			flag := mode
			if mode == "quiet-all-moved" {
				flag = "quiet"
			}
			args = append(args, "--"+flag)
			out, stderr, err := executeRootCapture(t, contextWithBaseURL(t.Context(), env.URL), args...)
			if mode == "quiet-all-moved" {
				require.NoError(t, err)
				require.Empty(t, out)
				require.Empty(t, stderr)
				return
			}
			require.Error(t, err)
			require.Equal(t, ExitConflict, exitCodeForErr(err, true))
			switch mode {
			case "quiet":
				require.Empty(t, stderr)
				require.Contains(t, out, "1 moved, 1 refused")
				require.Contains(t, out, "result=refused")
			case "agent":
				require.Contains(t, out, "refused=1")
				require.Contains(t, out, "result=refused")
				require.Contains(t, stderr, "some issues were refused")
			case "json":
				var result struct {
					Summary moveBatchSummary  `json:"summary"`
					Results []moveBatchResult `json:"results"`
				}
				require.NoError(t, json.Unmarshal([]byte(out), &result))
				require.Equal(t, 1, result.Summary.Refused)
				require.Len(t, result.Results, 2)
				require.Equal(t, "refused", result.Results[1].Result)
				require.Contains(t, stderr, "some issues were refused")
			}
		})
	}
}

func TestMoveBatchTimeoutRecovery(t *testing.T) {
	for _, mode := range []string{"recover", "second timeout", "lookup failed", "first 500", "serial 500"} {
		t.Run(mode, func(t *testing.T) {
			again := mode == "second timeout"
			env, dir, source, target, first := setupMoveCLIProjects(t)
			t.Setenv("KATA_HTTP_TIMEOUT", "500ms")
			issues := []db.Issue{first}
			refs := []string{first.UID}
			for range 7 {
				issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: source.ID, Title: "issue", Author: "tester"})
				require.NoError(t, err)
				issues = append(issues, issue)
				refs = append(refs, issue.UID)
			}
			var calls, active atomic.Int32
			dispatch := make([]atomic.Int32, len(issues))
			base := interceptingProxyWithForward(t, env, func(w http.ResponseWriter, r *http.Request, proxy http.Handler) bool {
				if mode == "lookup failed" && calls.Load() >= 6 && r.URL.Path == "/api/v1/issues/"+first.UID {
					http.Error(w, "unavailable", 500)
					return true
				}
				if !strings.HasSuffix(r.URL.Path, "/actions/move") {
					return false
				}
				n := calls.Add(1)
				if mode == "first 500" {
					for i, issue := range issues {
						if strings.Contains(r.URL.Path, issue.UID) {
							dispatch[i].Store(n)
							break
						}
					}
				}
				if mode == "first 500" && n == 1 {
					_, _ = io.Copy(io.Discard, r.Body)
					<-r.Context().Done()
					return true
				}
				if mode == "first 500" || mode == "serial 500" && n == 7 {
					proxy.ServeHTTP(httptest.NewRecorder(), r)
					http.Error(w, "unavailable", 500)
					return true
				}
				if n <= 6 {
					if strings.Contains(r.URL.Path, issues[5].UID) {
						proxy.ServeHTTP(httptest.NewRecorder(), r)
					} else {
						_, _ = io.Copy(io.Discard, r.Body)
					}
					<-r.Context().Done()
					return true
				}
				if active.Add(1) != 1 {
					t.Error("concurrent recovery moves")
				}
				defer active.Add(-1)
				if again && n == 7 {
					_, _ = io.Copy(io.Discard, r.Body)
					<-r.Context().Done()
					return true
				}
				proxy.ServeHTTP(w, r)
				return true
			})
			args := append([]string{"move"}, refs...)
			out, _, err := runCLIAgainst(t, base, dir, append(args, target.Name, "--comment", "moved", "--json")...)
			require.Error(t, err)
			require.Equal(t, ExitDaemonUnavail, exitCodeForErr(err, true))
			var reply struct {
				Results []moveBatchResult `json:"results"`
			}
			require.NoError(t, json.Unmarshal([]byte(out), &reply))
			require.Len(t, reply.Results, 8)
			if mode == "first 500" {
				require.Greater(t, int(calls.Load()), 1)
				require.LessOrEqual(t, int(calls.Load()), 6)
				var moved, unknown int
				for i, row := range reply.Results {
					switch dispatch[i].Load() {
					case 0:
						require.Equal(t, "unattempted", row.Result)
						require.Equal(t, "not_sent", row.Comment)
					case 1:
						require.Equal(t, "unknown", row.Result)
						require.Equal(t, "not_sent", row.Comment)
						unknown++
					default:
						require.Equal(t, "moved", row.Result)
						moved++
					}
				}
				require.Equal(t, 1, unknown)
				require.EqualValues(t, calls.Load(), moved+unknown)
				return
			}
			if mode == "serial 500" {
				require.EqualValues(t, 7, calls.Load())
				require.Equal(t, "moved", reply.Results[6].Result)
				require.Equal(t, "unattempted", reply.Results[7].Result)
				require.Equal(t, "not_sent", reply.Results[7].Comment)
				return
			}
			if mode == "lookup failed" {
				require.EqualValues(t, 6, calls.Load())
			} else {
				require.EqualValues(t, 8, calls.Load())
			}
			for i, issue := range issues {
				row := reply.Results[i]
				stored, e := env.DB.IssueByID(t.Context(), issue.ID)
				require.NoError(t, e)
				comments, e := env.DB.CommentsByIssue(t.Context(), issue.ID)
				require.NoError(t, e)
				if mode == "lookup failed" && i >= 6 {
					require.Equal(t, "unattempted", row.Result)
					require.Equal(t, "not_sent", row.Comment)
					require.Empty(t, comments)
					continue
				}
				if i < 5 || again && i == 6 {
					require.Equal(t, "unknown", row.Result)
					require.Contains(t, row.Hint, "kata comment "+issue.UID)
					require.Contains(t, row.Hint, "may have moved more than once. A request timed out; raise KATA_HTTP_TIMEOUT.")
					require.Equal(t, "not_sent", row.Comment)
					require.Equal(t, source.ID, stored.ProjectID)
					require.Empty(t, comments)
					continue
				}
				require.Equal(t, "moved", row.Result)
				require.Equal(t, "sent", row.Comment)
				require.Equal(t, target.ID, stored.ProjectID)
				require.Len(t, comments, 1)
			}
		})
	}
}

func TestMoveBatchUnconfirmed(t *testing.T) {
	for _, mode := range []string{"504", "third", "same", "double timeout", "wrong UID", "moved"} {
		t.Run(mode, func(t *testing.T) {
			env, dir, source, target, issue := setupMoveCLIProjects(t)
			if mode == "same" {
				target = source
			}
			t.Setenv("KATA_HTTP_TIMEOUT", "500ms")
			var other db.Issue
			if mode == "wrong UID" {
				var err error
				other, _, err = env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: target.ID, Title: "other", Author: "tester"})
				require.NoError(t, err)
			}
			var moves, comments atomic.Int32
			base := interceptingProxyWithForward(t, env, func(w http.ResponseWriter, r *http.Request, proxy http.Handler) bool {
				switch {
				case strings.HasSuffix(r.URL.Path, "/comments"):
					comments.Add(1)
				case strings.HasSuffix(r.URL.Path, "/actions/move"):
					if moves.Add(1) > 1 {
						return false
					}
					switch mode {
					case "moved":
						proxy.ServeHTTP(httptest.NewRecorder(), r)
						http.Error(w, "unavailable", 500)
					case "504":
						http.Error(w, "timeout", http.StatusGatewayTimeout)
					case "double timeout":
						_, _ = io.Copy(io.Discard, r.Body)
						<-r.Context().Done()
					default:
						panic(http.ErrAbortHandler)
					}
					return true
				case r.Method == "GET" && moves.Load() > 0 && mode != "same" && strings.Contains(r.URL.Path, issue.UID):
					switch mode {
					case "double timeout":
						<-r.Context().Done()
					case "wrong UID":
						_, _ = fmt.Fprintf(w, `{"issue":{"uid":%q,"project_id":%d,"short_id":%q}}`, other.UID, other.ProjectID, other.ShortID)
					case "third":
						_, _ = fmt.Fprintf(w, `{"issue":{"uid":%q,"project_id":999,"short_id":"abc4"}}`, issue.UID)
					default:
						http.Error(w, "unavailable", 500)
					}
					return true
				}
				return false
			})
			path := filepath.Join(t.TempDir(), "refs")
			require.NoError(t, os.WriteFile(path, []byte(source.Name+"#"+issue.ShortID), 0600))
			out, _, moveErr := runCLIAgainst(t, base, dir, "move", target.Name, "--refs-from", path, "--comment", "moved", "--json")
			var reply struct {
				Results []moveBatchResult `json:"results"`
			}
			require.NoError(t, json.Unmarshal([]byte(out), &reply))
			require.Len(t, reply.Results, 1)
			row := reply.Results[0]
			require.Equal(t, "unknown", row.Result)
			require.Error(t, moveErr)
			require.Equal(t, "not_sent", row.Comment)
			require.Zero(t, comments.Load())
			require.Equal(t, source.ID, row.SourceID)
			require.Equal(t, target.ID, row.TargetID)
			require.EqualValues(t, 1, moves.Load())
			require.Equal(t, 1, strings.Count(row.Hint, "kata show"))
			if mode == "moved" {
				_, command, ok := strings.Cut(row.Hint, "kata ")
				require.True(t, ok)
				command, _, ok = strings.Cut(command, " --workspace ")
				require.True(t, ok)
				shown, _, showErr := runCLIAgainst(t, env.URL, dir, strings.Fields(command)...)
				require.NoError(t, showErr)
				var got struct {
					Issue db.Issue `json:"issue"`
				}
				require.NoError(t, json.Unmarshal([]byte(shown), &got))
				require.Equal(t, target.ID, got.Issue.ProjectID)
			}
			require.Contains(t, row.Hint, fmt.Sprintf("kata show %s --project %d --json --workspace %s", issue.UID, source.ID, shellQuote(dir)))
			require.Contains(t, row.Hint, "issue.project_id")
			require.Contains(t, row.Hint, "move history")
			require.Contains(t, row.Hint, "kata comment "+issue.UID)
			require.Regexp(t, "--idempotency-key [A-Z0-9]{26}", row.Hint)
			require.Equal(t, mode == "double timeout", strings.Contains(row.Hint, "KATA_HTTP_TIMEOUT"))
			require.LessOrEqual(t, strings.Count(row.Hint, "KATA_HTTP_TIMEOUT"), 1)
			if mode == "third" {
				require.Contains(t, row.Message, "999")
			}
		})
	}
}

func TestMoveBatchTimeoutBeforeSend(t *testing.T) {
	run := func(t *testing.T, timeouts int32) {
		env, _, source, target, issue := setupMoveCLIProjects(t)
		var calls atomic.Int32
		a := daemonAPI{ctx: t.Context(), baseURL: env.URL, client: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if strings.HasSuffix(r.URL.Path, "/actions/move") && calls.Add(1) <= timeouts {
				if err := r.Body.Close(); err != nil {
					return nil, err
				}
				return nil, &daemonTransportError{method: r.Method, phase: "connect", cause: context.DeadlineExceeded}
			}
			return http.DefaultTransport.RoundTrip(r)
		})}}
		client, err := kataclient.NewWithHTTPClient(env.URL, a.client)
		require.NoError(t, err)
		projects, err := loadProjectRefs(a)
		require.NoError(t, err)
		var halt atomic.Bool
		results := []moveBatchResult{{Result: "unattempted"}}
		p := resolveMoveBatchOne(a, client, projects, flags.Project, nil, moveBatchRow{Ref: source.Name + "#" + issue.ShortID, Target: target.Name}, &results[0], &halt)
		require.NotNil(t, p)
		moveBatchOne(a, client, p, &results[0], "tester", false, &halt)
		require.Equal(t, "unattempted", results[0].Result)
		require.Contains(t, results[0].Hint, "KATA_HTTP_TIMEOUT")
		if !halt.Load() {
			t.Error("connect timeout did not halt parallel moves")
		}
		prepared := []*moveBatchPrepared{p}
		if timeouts == 2 {
			next, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: source.ID, Title: "next", Author: "tester"})
			require.NoError(t, err)
			results = append(results, moveBatchResult{Result: "unattempted"})
			var resolveHalt atomic.Bool
			q := resolveMoveBatchOne(a, client, projects, flags.Project, nil, moveBatchRow{Ref: source.Name + "#" + next.ShortID, Target: target.Name}, &results[1], &resolveHalt)
			require.NotNil(t, q)
			prepared = append(prepared, q)
		}
		recoverMoveBatch(a, client, prepared, results, "tester", false)
		if timeouts == 2 {
			require.Equal(t, "unattempted", results[0].Result)
			require.EqualValues(t, 2, calls.Load(), "recovery sent the next row after a second connect timeout")
			require.Equal(t, "unattempted", results[1].Result)
			return
		}
		require.Equal(t, "moved", results[0].Result)
		require.EqualValues(t, 2, calls.Load())
	}
	t.Run("retry succeeds", func(t *testing.T) { run(t, 1) })
	t.Run("retry times out before send", func(t *testing.T) { run(t, 2) })
}
