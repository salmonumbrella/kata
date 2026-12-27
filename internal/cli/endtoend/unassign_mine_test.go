package endtoend

import (
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestUnassignMineProject(t *testing.T) {
	const a = "00000000-0000-4000-8000-000000000001"
	const b = "00000000-0000-4000-8000-000000000002"
	for _, key := range []string{"CODEX_THREAD_ID", "CODEX_SESSION_ID", "KATA_TRANSCRIPT_AGENT", "KATA_TRANSCRIPT_SESSION_ID"} {
		t.Setenv(key, "")
	}
	hub := testenv.New(t)
	hubDir, pid := realdaemon.InitLocalBoundWorkspace(t, hub, "sample")
	env, dir, _, _ := claimSpoke(t, hub, pid, hub.URL, "bot")
	read := func(uid string) db.Issue {
		t.Helper()
		issue, err := hub.DB.IssueByUID(t.Context(), uid, db.IncludeDeletedNo)
		require.NoError(t, err)
		return issue
	}
	p := realdaemon.CreateIssueViaHTTPFull(t, env, dir, "P")
	q := realdaemon.CreateIssueViaHTTPFull(t, env, dir, "Q")
	t.Setenv("CLAUDE_CODE_SESSION_ID", a)
	for _, ref := range []string{p.ShortID, q.ShortID} {
		realdaemon.RunCLI(t, env, dir, "--as", "bot", "claim", ref, "--ttl", "1h")
	}

	// Take Q directly on the hub while the spoke still lists A's claim.
	t.Setenv("CLAUDE_CODE_SESSION_ID", b)
	realdaemon.RunCLI(t, hub, hubDir, "--as", "bot", "claim", q.UID, "--force", "--ttl", "2h")
	taken := read(q.UID)
	t.Setenv("CLAUDE_CODE_SESSION_ID", a)
	out, err := realdaemon.RunCLICapture(t, env, dir, "--as", "bot", "unassign", "--mine")
	_ = clitest.RequireCLIError(t, err, cli.ExitConflict)
	require.Contains(t, out, "#"+p.ShortID+" unassigned")
	released := read(p.UID)
	require.Nil(t, released.Owner)
	require.Nil(t, released.AssignmentExpiresOn)
	require.Contains(t, out, "#"+q.ShortID+" skipped")
	require.Equal(t, taken, read(q.UID))
}
