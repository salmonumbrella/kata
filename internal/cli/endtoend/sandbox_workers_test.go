package endtoend

import (
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

// Operators run the checks under "Prove the boundary" in the sandbox worker
// guide before they start a fleet. Two workers under one parent must get the
// results and error codes that the guide lists.
func TestSandboxWorkersStayIsolated(t *testing.T) {
	const bootstrap = "bootstrap-token"
	env := testenv.New(t, testenv.WithAuthToken(bootstrap), testenv.WithRequireTokenIdentity())
	ctx := t.Context()
	project, err := env.DB.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	seed := func(title string, links ...db.InitialLink) db.Issue {
		t.Helper()
		issue, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: title, Author: "coordinator", Links: links})
		require.NoError(t, err)
		return issue
	}
	ref := func(issue db.Issue) string { return project.Name + "#" + issue.ShortID }

	runJSON := func(token string, dst any, args ...string) {
		t.Helper()
		t.Setenv("KATA_AUTH_TOKEN", token)
		out := realdaemon.RequireCmdOutput(t, env, append(args, "--json")...)
		require.NoError(t, json.Unmarshal([]byte(out), dst))
	}
	denied := func(token, code string, args ...string) {
		t.Helper()
		t.Setenv("KATA_AUTH_TOKEN", token)
		_, err := realdaemon.RunCmdOutput(t, env, args...)
		var ce *cli.Error
		require.ErrorAs(t, err, &ce)
		require.Equal(t, code, ce.Code)
	}
	read := func(token string, issue db.Issue) {
		t.Helper()
		var shown clitest.IssueResponse
		runJSON(token, &shown, "show", ref(issue))
		require.Equal(t, issue.UID, shown.Issue.UID)
	}
	search := func(token, word string) []clitest.IssueResponse {
		t.Helper()
		var found struct {
			Results []clitest.IssueResponse `json:"results"`
		}
		runJSON(token, &found, "search", word, "--project", project.Name)
		return found.Results
	}
	mint := func(root db.Issue, actor string) (int64, string) {
		t.Helper()
		path := clitest.PrivateTokenFilePath(t)
		var created struct {
			Token struct {
				ID int64 `json:"id"`
			} `json:"token"`
		}
		runJSON(bootstrap, &created, "tokens", "create", "--issue", ref(root),
			"--actor", actor, "--expires-in", "4h", "--token-file", path)
		secret, err := os.ReadFile(path) //nolint:gosec // Test-owned token file.
		require.NoError(t, err)
		return created.Token.ID, strings.TrimSpace(string(secret))
	}

	parent := db.InitialLink{Type: "parent", ToNumber: seed("Batch").ID}
	a, b := seed("alphacase", parent), seed("betacase", parent)
	tokenAID, tokenA := mint(a, "case-a")
	_, tokenB := mint(b, "case-b")

	for _, worker := range []struct {
		token, actor string
		own, other   db.Issue
	}{
		{tokenA, "case-a", a, b},
		{tokenB, "case-b", b, a},
	} {
		read(worker.token, worker.own)
		var child struct {
			Issue struct {
				Author string `json:"author"`
			} `json:"issue"`
		}
		runJSON(worker.token, &child, "create", "Test result", "--project", project.Name, "--parent", ref(worker.own))
		require.Equal(t, worker.actor, child.Issue.Author)
		denied(worker.token, "issue_not_found", "show", ref(worker.other))
		require.Len(t, search(worker.token, worker.own.Title), 1)
		require.Empty(t, search(worker.token, worker.other.Title))
		denied(worker.token, "scoped_operation_forbidden", "tokens", "list")
	}

	var revoked json.RawMessage
	runJSON(bootstrap, &revoked, "tokens", "revoke", strconv.FormatInt(tokenAID, 10))
	denied(tokenA, "token_invalid", "show", ref(a))
	read(tokenB, b)

	shortID, short := mint(a, "case-a")
	read(short, a)
	_, err = env.DB.ExecContext(ctx, "UPDATE api_tokens SET expires_at = ? WHERE id = ?", "2000-01-01T00:00:00.000Z", shortID)
	require.NoError(t, err)
	denied(short, "token_invalid", "show", ref(a))
}
