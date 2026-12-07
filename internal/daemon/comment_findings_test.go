package daemon_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestCommentFindingWriteAndKeyReuse(t *testing.T) {
	h, ts, pid, id := bootstrapProjectWithIssue(t)
	path := issueURL(pid, id, "comments")
	body := map[string]any{"actor": "reviewer", "body": "The parser drops this value.", "finding_severity": "blocker", "finding_scope": " internal/parser.go:L10-L20 ", "finding_key": "review-r1-1"}
	first := postWithHeader(t, ts, path, nil, body)
	requireOK(t, first)
	var created struct {
		Comment db.Comment
		Changed bool
	}
	require.NoError(t, json.Unmarshal(first.body, &created))
	require.True(t, created.Changed)
	require.Equal(t, db.CommentFinding{FindingSeverity: "blocker", FindingScope: "internal/parser.go:L10-L20", FindingKey: "review-r1-1"}, created.Comment.CommentFinding)

	body["body"] = "The same finding from a later review round."
	again := postWithHeader(t, ts, path, nil, body)
	requireOK(t, again)
	var reused struct {
		Comment db.Comment
		Changed bool
	}
	require.NoError(t, json.Unmarshal(again.body, &reused))
	require.False(t, reused.Changed)
	require.Equal(t, created.Comment.UID, reused.Comment.UID)
	comments, err := h.DB().CommentsByIssue(t.Context(), id)
	require.NoError(t, err)
	require.Len(t, comments, 1, "a reused key must not add a comment")

	for _, bad := range []map[string]any{
		{"actor": "reviewer", "body": "Bad", "finding_severity": "critical"},
		{"actor": "reviewer", "body": "Bad", "finding_severity": "nit", "finding_scope": "a.go\nb.go"},
		{"actor": "reviewer", "body": "Bad", "finding_scope": "a.go"},
	} {
		require.Equal(t, 400, postWithHeader(t, ts, path, nil, bad).status, bad)
	}

	handle := "c:" + strings.ToLower(created.Comment.UID[20:])
	accept := map[string]any{"actor": "owner", "body": "Too short.", "reply_to": handle, "kind": "reply", "finding_disposition": "accepted_risk"}
	require.Equal(t, 400, postWithHeader(t, ts, path, nil, accept).status)
	accept["kind"] = "confirm"
	accept["body"] = "The parser path only runs in the offline importer, which nobody uses."
	require.Equal(t, 400, postWithHeader(t, ts, path, nil, accept).status, "accepted risk must be a plain reply")
	accept["kind"] = "reply"
	accepted := postWithHeader(t, ts, path, nil, accept)
	requireOK(t, accepted)
	require.Contains(t, string(accepted.body), `"finding_disposition":"accepted_risk"`)

	var acceptedOut struct{ Comment db.Comment }
	require.NoError(t, json.Unmarshal(accepted.body, &acceptedOut))
	editPath := path + "/" + acceptedOut.Comment.UID
	resp, bs := patchJSON(t, ts, editPath, map[string]any{"actor": "owner", "body": "ok"})
	require.Equal(t, 400, resp.StatusCode, "an edit must keep the accepted-risk rationale: %s", bs)
	resp, bs = patchJSON(t, ts, editPath, map[string]any{"actor": "owner", "body": "The offline importer is the only caller of this parser path, and it is retired."})
	require.Equal(t, 200, resp.StatusCode, string(bs))
	resp, bs = patchJSON(t, ts, path+"/"+created.Comment.UID, map[string]any{"actor": "reviewer", "body": "Short."})
	require.Equal(t, 200, resp.StatusCode, "a finding root has no rationale minimum: %s", bs)
}

func withOpenBlockers(mode string) serverOption {
	return func(cfg *daemon.ServerConfig) { cfg.CloseVerification.OpenBlockers = mode }
}

func TestShowFindingsAndOpenBlockerCloseGuard(t *testing.T) {
	for _, mode := range []string{"", daemon.OpenBlockersWarn, daemon.OpenBlockersBlock, daemon.OpenBlockersOff} {
		t.Run("mode="+mode, func(t *testing.T) {
			h, pid := bootstrapProject(t, withOpenBlockers(mode))
			ts := h.ts.(*httptest.Server)
			ctx := t.Context()
			issue, _, err := h.DB().CreateIssue(ctx, db.CreateIssueParams{ProjectID: pid, Author: "x", Title: "Reviewed"})
			require.NoError(t, err)
			other, _, err := h.DB().CreateIssue(ctx, db.CreateIssueParams{ProjectID: pid, Author: "x", Title: "Other"})
			require.NoError(t, err)
			finding := func(issueID int64, severity string) db.Comment {
				c, _, err := h.DB().CreateComment(ctx, db.CreateCommentParams{IssueID: issueID, Author: "reviewer", Body: severity + " finding", CommentFinding: db.CommentFinding{FindingSeverity: severity}})
				require.NoError(t, err)
				return c
			}
			nit := finding(issue.ID, db.FindingSeverityNit)
			blocker := finding(issue.ID, db.FindingSeverityBlocker)
			major := finding(issue.ID, db.FindingSeverityMajor)
			fixed := finding(issue.ID, db.FindingSeverityBlocker)
			finding(other.ID, db.FindingSeverityBlocker)
			_, _, err = h.DB().CreateComment(ctx, db.CreateCommentParams{IssueID: other.ID, Author: "worker", Body: "Fixed in the parser and covered by the parser regression test.", ReplyToUID: fixed.UID, ReplyKind: "confirm"})
			require.NoError(t, err)

			type showBody struct {
				Comments []struct {
					UID             string `json:"uid"`
					Handle          string `json:"handle"`
					FindingSeverity string `json:"finding_severity"`
					FindingStatus   string `json:"finding_status"`
				} `json:"comments"`
			}
			show := func(view string) showBody {
				var out showBody
				getAndUnmarshal(t, ts, issuePathRef(pid, issue.ShortID, "")+"?findings="+view, 200, &out)
				return out
			}
			open := show("open")
			require.Len(t, open.Comments, 3, "the other issue's finding and the confirmed finding stay out")
			require.Equal(t, []string{blocker.UID, major.UID, nit.UID}, []string{open.Comments[0].UID, open.Comments[1].UID, open.Comments[2].UID})
			all := show("all")
			require.Len(t, all.Comments, 4)
			require.Equal(t, fixed.UID, all.Comments[1].UID)
			require.Equal(t, "resolved", all.Comments[1].FindingStatus)

			path := issuePathRef(pid, issue.ShortID, "actions/close")
			body := map[string]any{"actor": "worker", "reason": "done", "message": "Implemented the example behavior and ran the focused tests.", "evidence": []map[string]any{{"type": "test", "command": "go test ./internal/example"}}}
			closed := postWithHeader(t, ts, path, nil, body)
			switch mode {
			case daemon.OpenBlockersBlock:
				require.Equal(t, 409, closed.status, string(closed.body))
				require.Contains(t, string(closed.body), "open_blocker_findings")
				require.Contains(t, string(closed.body), open.Comments[0].Handle)
				accept := map[string]any{"actor": "owner", "body": "The blocking path only runs in the retired importer; we keep the risk.", "reply_to": open.Comments[0].Handle, "kind": "reply", "finding_disposition": "accepted_risk"}
				requireOK(t, postWithHeader(t, ts, issuePathRef(pid, issue.ShortID, "comments"), nil, accept))
				closed = postWithHeader(t, ts, path, nil, body)
				requireOK(t, closed)
				require.NotContains(t, string(closed.body), "open_blocker_findings")
			case daemon.OpenBlockersOff:
				requireOK(t, closed)
				require.NotContains(t, string(closed.body), "open_blocker_findings")
			default:
				requireOK(t, closed)
				var out struct {
					Changed             bool     `json:"changed"`
					OpenBlockerFindings []string `json:"open_blocker_findings"`
				}
				require.NoError(t, json.Unmarshal(closed.body, &out))
				require.True(t, out.Changed)
				require.Equal(t, []string{open.Comments[0].Handle}, out.OpenBlockerFindings)
			}
		})
	}
}

func blockOpenBlockers(cfg *daemon.ServerConfig) {
	cfg.CloseVerification.OpenBlockers = daemon.OpenBlockersBlock
}

var doneClose = map[string]any{"actor": "worker", "reason": "done", "message": "Implemented the example behavior and ran the focused tests.", "evidence": []map[string]any{{"type": "test", "command": "go test ./internal/example"}}}

func TestRefutedFixReopensBlocker(t *testing.T) {
	h, pid := bootstrapProject(t, blockOpenBlockers)
	ts := h.ts.(*httptest.Server)
	ctx := t.Context()
	issue, _, err := h.DB().CreateIssue(ctx, db.CreateIssueParams{ProjectID: pid, Author: "x", Title: "Reviewed"})
	require.NoError(t, err)
	fixer, _, err := h.DB().CreateIssue(ctx, db.CreateIssueParams{ProjectID: pid, Author: "x", Title: "Fix"})
	require.NoError(t, err)
	blocker, _, err := h.DB().CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "reviewer", Body: "Parser drops the last value.", CommentFinding: db.CommentFinding{FindingSeverity: db.FindingSeverityBlocker}})
	require.NoError(t, err)
	confirm, _, err := h.DB().CreateComment(ctx, db.CreateCommentParams{IssueID: fixer.ID, Author: "worker", Body: "Fixed in abc1234 and verified with the parser regression test.", ReplyToUID: blocker.UID, ReplyKind: "confirm"})
	require.NoError(t, err)
	_, _, err = h.DB().CreateComment(ctx, db.CreateCommentParams{IssueID: fixer.ID, Author: "reviewer", Body: "The fix fails for trailing commas; the regression test never covers that input.", ReplyToUID: confirm.UID, ReplyKind: "refute"})
	require.NoError(t, err)

	var open struct {
		Comments []struct{ UID string } `json:"comments"`
	}
	getAndUnmarshal(t, ts, issuePathRef(pid, issue.ShortID, "")+"?findings=open", 200, &open)
	require.Len(t, open.Comments, 1, "a refuted fix leaves the blocker open")
	closed := postWithHeader(t, ts, issuePathRef(pid, issue.ShortID, "actions/close"), nil, doneClose)
	require.Equal(t, 409, closed.status, string(closed.body))

	wontfix := map[string]any{"actor": "worker", "reason": "wontfix", "message": "We are retiring the parser this quarter, so this work will not happen."}
	requireOK(t, postWithHeader(t, ts, issuePathRef(pid, issue.ShortID, "actions/close"), nil, wontfix))
}

func TestOpenBlockerGuardCountsResolutionsOutsideTokenScope(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity(), blockOpenBlockers)
	ctx := t.Context()
	project, err := env.DB.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	root := createScopedHTTPTestIssue(t, env, project.ID, "Allowed root", nil)
	inside := createScopedHTTPTestIssue(t, env, project.ID, "Reviewed work", &root)
	outside := createScopedHTTPTestIssue(t, env, project.ID, "Outside fix", nil)
	blocker, _, err := env.DB.CreateComment(ctx, db.CreateCommentParams{IssueID: inside.ID, Author: "reviewer", Body: "Parser drops the last value.", CommentFinding: db.CommentFinding{FindingSeverity: db.FindingSeverityBlocker}})
	require.NoError(t, err)
	_, _, err = env.DB.CreateComment(ctx, db.CreateCommentParams{IssueID: outside.ID, Author: "coordinator", Body: "Fixed in abc1234 and verified with the parser regression test.", ReplyToUID: blocker.UID, ReplyKind: "confirm"})
	require.NoError(t, err)
	_, _, err = env.DB.CreateAPIToken(ctx, db.CreateAPITokenParams{
		PlaintextToken: "worker-token", Actor: "worker", AdminActor: db.BootstrapActor,
		Scope:     &db.APITokenScope{Kind: db.APITokenScopeIssueSubtree, ProjectUID: project.UID, RootIssueUID: root.UID},
		ExpiresAt: new(time.Now().UTC().Add(time.Hour)),
	})
	require.NoError(t, err)
	base := "/api/v1/projects/" + strconv.FormatInt(project.ID, 10) + "/issues/" + inside.ShortID
	worker := map[string]string{"Authorization": "Bearer worker-token"}
	resp, body := envDoRaw(t, env, http.MethodGet, base+"?findings=all", nil, worker)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	require.Contains(t, string(body), `"finding_status":"resolved"`, "show agrees with the close guard")
	require.NotContains(t, string(body), "abc1234", "the outside resolution stays hidden")
	resp, body = envDoRaw(t, env, http.MethodGet, base+"?findings=open", nil, worker)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	require.NotContains(t, string(body), blocker.UID)
	resp, body = envDoRaw(t, env, http.MethodPost, base+"/actions/close", doneClose, worker)
	require.Equal(t, http.StatusOK, resp.StatusCode, "a blocker resolved outside the token scope is resolved: %s", body)
	require.NotContains(t, string(body), "open_blocker_findings")
}
