package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestInboxBroadcastRetainsPointer(t *testing.T) {
	request := inboxRequest{From: "coordinator", Message: "Please inspect this comment", Re: "01ARZ3NDEKTSV4RRFFQ69G5FAV", Broadcast: true}
	got := inboxAttentionText(request)
	if !strings.Contains(got, request.Re) {
		t.Fatalf("broadcast comment pointer absent: %s", got)
	}
}

func createInboxMoveRequest(t *testing.T, env *testenv.Env, finding db.Issue, owner *string) (db.Issue, db.Comment) {
	t.Helper()
	comment, _, err := env.DB.CreateComment(t.Context(), db.CreateCommentParams{
		IssueID: finding.ID, Author: "author", Body: "Check this finding",
	})
	require.NoError(t, err)
	request, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: finding.ProjectID, Title: "Review request", Author: "lead", Owner: owner,
	})
	require.NoError(t, err)
	return request, comment
}

func TestInboxUnavailableReAfterMove(t *testing.T) {
	t.Run("finding first", func(t *testing.T) {
		env, dir, source, target, finding := setupMoveCLIProjects(t)
		request, comment := createInboxMoveRequest(t, env, finding, nil)
		runCLIAs(t, env, dir, "lead", "--project", source.Name, "notify", request.ShortID,
			"--to", "worker/review", "--re", comment.UID, "--message", "Inspect this finding")

		checkInbox := func(project string, unavailable bool) {
			t.Helper()
			out := requireCmdOutput(t, env, "inbox", "--for", "worker/review", "--all", "--agent")
			require.Contains(t, out, "OK inbox count=1")
			require.Contains(t, out, "project="+project)
			require.Contains(t, out, "from=lead")
			require.Contains(t, out, `message="Inspect this finding"`)
			require.Contains(t, out, "re="+comment.UID)
			if unavailable {
				require.Contains(t, out, "re="+comment.UID+" re_unavailable=true")
			} else {
				require.NotContains(t, out, "re_unavailable=")
			}
		}

		checkInbox(source.Name, false)
		runCLI(t, env, dir, "--project", source.Name, "move", finding.ShortID, target.Name, "--single")
		checkInbox(source.Name, true)
		runCLI(t, env, dir, "--project", source.Name, "move", request.ShortID, target.Name, "--single")
		checkInbox(target.Name, false)
	})

	t.Run("request first", func(t *testing.T) {
		env, dir, source, target, finding := setupMoveCLIProjects(t)
		request, comment := createInboxMoveRequest(t, env, finding, new("reader"))
		runCLIAs(t, env, dir, "lead", "--project", source.Name, "notify", request.ShortID,
			"--broadcast", "--re", comment.UID, "--message", "Inspect this finding")
		runCLI(t, env, dir, "--project", source.Name, "move", request.ShortID, target.Name, "--single")

		readRequest := func() map[string]any {
			t.Helper()
			out := runCLI(t, env, dir, "--project", target.Name, "inbox", "--for", "reader", "--json")
			var inbox struct {
				Requests []map[string]any `json:"requests"`
			}
			require.NoError(t, json.Unmarshal([]byte(out), &inbox))
			require.Len(t, inbox.Requests, 1)
			row := inbox.Requests[0]
			require.Equal(t, comment.UID, row["re"])
			require.Equal(t, true, row["broadcast"])
			return row
		}
		require.Equal(t, true, readRequest()["re_unavailable"])
		human := runCLI(t, env, dir, "--project", target.Name, "inbox", "--for", "reader")
		require.Contains(t, human, "broadcast from lead re "+comment.UID+" (unavailable in this project): Inspect this finding")

		runCLI(t, env, dir, "--project", source.Name, "move", finding.ShortID, target.Name, "--single")
		require.NotContains(t, readRequest(), "re_unavailable")
	})
}

func TestInboxRefreshesLaterHandleCollision(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: pid, Title: "Finding", Author: "coordinator"})
	require.NoError(t, err)
	target, _, err := env.DB.CreateComment(t.Context(), db.CreateCommentParams{IssueID: issue.ID, Author: "reader", Body: "Original finding"})
	require.NoError(t, err)
	_, err = runCLICapture(t, env, dir, "--as", "worker", "comment", issue.ShortID, "--refute", target.UID, "--body", "The finding does not reproduce under independent verification.")
	require.NoError(t, err)
	comments, err := env.DB.CommentsByIssue(t.Context(), issue.ID)
	require.NoError(t, err)
	require.Len(t, comments, 2)
	var reply db.Comment
	for _, c := range comments {
		if c.UID != target.UID {
			reply = c
		}
	}
	later, _, err := env.DB.CreateComment(t.Context(), db.CreateCommentParams{IssueID: issue.ID, Author: "other-reader", Body: "Later unrelated comment"})
	require.NoError(t, err)
	collision := []byte(reply.UID)
	pos := len(collision) - 7
	if collision[pos] == '0' {
		collision[pos] = '1'
	} else {
		collision[pos] = '0'
	}
	_, err = env.DB.ExecContext(t.Context(), "UPDATE comments SET uid=? WHERE id=?", string(collision), later.ID)
	require.NoError(t, err)
	out, err := runCLICapture(t, env, dir, "inbox", "--for", "reader")
	require.NoError(t, err)
	t.Log(out)
	require.Contains(t, out, "c:"+strings.ToLower(reply.UID[len(reply.UID)-7:]), "inbox handles must remain unambiguous when later comments collide")
}

const (
	inboxReplyUID   = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	inboxRequestUID = "01ARZ3NDEKTSV4RRFFQ69G5FAW"
)

func runInboxWithThreads(t *testing.T, version string, replyStatus int, args ...string) (string, string) {
	t.Helper()
	all := slices.Contains(args, "--all")
	contextOutput := slices.Contains(args, "--context")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/health":
			_, _ = fmt.Fprintf(w, `{"ok":true,"api_schema_version":%q}`, version)
		case "/api/v1/projects/resolve":
			_, _ = w.Write([]byte(`{"project":{"id":1,"name":"example-project"}}`))
		case "/api/v1/projects/1/issues", "/api/v1/issues":
			if all != (r.URL.Path == "/api/v1/issues") {
				t.Errorf("unexpected list route: %s", r.URL)
			}
			query := r.URL.Query()
			if (contextOutput && query.Has("check_re_for")) || (!contextOutput && query.Get("check_re_for") != "reader") {
				t.Errorf("unexpected availability query: %s", r.URL)
			}
			availability := ""
			if version == "0.147.0" && !contextOutput {
				availability = `"notification_re_available":false,`
			}
			_, _ = fmt.Fprintf(w, `{"issues":[
				{"project_id":1,"short_id":"abcd","qualified_id":"example-project#abcd","title":"Finding","metadata":{"notify.cmVhZGVy":{"from":"worker","message":"latest: reply c:9g5fav by worker","kind":"reply","re":%q}}},
				{"project_id":1,"short_id":"efgh","qualified_id":"example-project#efgh","title":"Other request",%s"metadata":{"notify.cmVhZGVy":{"from":"worker","message":"Inspect another finding","re":%q}}}
			]}`, inboxReplyUID, availability, inboxRequestUID)
		default:
			if r.URL.Path != "/api/v1/projects/1/issues/abcd" || r.URL.Query().Get("thread") != inboxReplyUID {
				t.Errorf("unexpected request: %s", r.URL)
				http.NotFound(w, r)
				return
			}
			w.WriteHeader(replyStatus)
			if replyStatus == http.StatusOK {
				_, _ = fmt.Fprintf(w, `{"comments":[{"uid":%q,"handle":"c:69g5fav"}]}`, inboxReplyUID)
				return
			}
			_, _ = w.Write([]byte(`{"error":{"code":"internal","message":"Refresh unavailable"}}`))
		}
	}))
	t.Cleanup(server.Close)
	base := []string{"inbox", "--for", "reader"}
	if !all {
		base = append(base, "--workspace", t.TempDir(), "--project", "example-project")
	}
	out, stderr, err := executeRootCapture(t, contextWithBaseURL(t.Context(), server.URL), append(base, args...)...)
	require.NoError(t, err)
	return out, stderr
}

func TestInboxRequestAvailability(t *testing.T) {
	for _, tc := range []struct {
		name        string
		version     string
		args        []string
		replyStatus int
		want        string
	}{
		{"project", "0.147.0", nil, http.StatusOK, " (unavailable in this project)"},
		{"all", "0.147.0", []string{"--all"}, http.StatusOK, " (unavailable in this project)"},
		{"old project", "0.146.0", nil, http.StatusOK, ""},
		{"old all", "0.146.0", []string{"--all"}, http.StatusOK, ""},
		{"context", "0.147.0", []string{"--context"}, http.StatusOK, ""},
		{"all context", "0.147.0", []string{"--all", "--context"}, http.StatusOK, ""},
		{"forbidden", "0.146.0", nil, http.StatusForbidden, ""},
		{"not found", "0.146.0", nil, http.StatusNotFound, ""},
		{"unavailable", "0.146.0", nil, http.StatusServiceUnavailable, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, stderr := runInboxWithThreads(t, tc.version, tc.replyStatus, tc.args...)
			require.Contains(t, out, "re "+inboxRequestUID+tc.want+": Inspect another finding")
			require.NotContains(t, out, "c:9g5fav")
			if tc.replyStatus == http.StatusOK {
				require.Contains(t, out, "latest: reply c:69g5fav by worker")
				return
			}
			require.Contains(t, out, "latest: reply "+inboxReplyUID+" by worker")
			require.NotContains(t, stderr, "could not refresh notification on efgh")
			if tc.replyStatus == http.StatusNotFound {
				require.NotContains(t, stderr, "could not refresh notification")
			} else {
				require.Contains(t, stderr, "could not refresh notification on abcd")
			}
		})
	}
}
