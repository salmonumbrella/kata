package endtoend

import (
	"encoding/json/v2"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
)

func TestAssign_RoundTrip(t *testing.T) {
	env, dir, _, ref := realdaemon.SetupWorkspaceWithIssue(t, "x")

	assert.Equal(t, "kata#"+ref+" assigned to alice", realdaemon.RunCLI(t, env, dir, "assign", ref, "alice"))
	assert.Equal(t, "kata#"+ref+" unassigned", realdaemon.RunCLI(t, env, dir, "unassign", ref))
	assert.Equal(t, "kata#"+ref+" already unassigned (no-op)", realdaemon.RunCLI(t, env, dir, "unassign", ref))
}

func TestAssignIfMatchKeepsCompetingTimedClaim(t *testing.T) {
	env, dir, pid, ref := realdaemon.SetupWorkspaceWithIssue(t, "Check the export")
	type status struct {
		Revision            int64      `json:"revision"`
		Owner               *string    `json:"owner"`
		AssignmentExpiresOn *time.Time `json:"assignment_expires_on"`
	}
	read := func() status {
		t.Helper()
		var s status
		require.NoError(t, json.Unmarshal([]byte(realdaemon.RunCLI(t, env, dir, "status", ref, "--json")), &s))
		return s
	}
	observed := read()
	require.Nil(t, observed.Owner)
	realdaemon.RunCLIAs(t, env, dir, "bob", "claim", ref, "--if-unowned", "--ttl", "2h")
	claimed := read()
	require.NotNil(t, claimed.Owner)
	assert.Equal(t, "bob", *claimed.Owner)
	require.NotNil(t, claimed.AssignmentExpiresOn)
	require.Greater(t, claimed.Revision, observed.Revision)

	_, err := realdaemon.RunCLICapture(t, env, dir, "--as", "lead", "assign", ref, "alice", "--if-match", strconv.FormatInt(observed.Revision, 10), "--comment", "handoff to alice")
	assert.Equal(t, "revision_conflict", clitest.RequireCLIError(t, err, cli.ExitConfirm).Code)
	assert.Equal(t, claimed, read())
	assert.Empty(t, realdaemon.FetchIssueViaHTTPWithComments(t, env, pid, ref).Comments)

	realdaemon.RunCLIAs(t, env, dir, "lead", "assign", ref, "alice", "--if-match", "rev-"+strconv.FormatInt(claimed.Revision, 10), "--comment", "handoff to alice")
	after := read()
	require.NotNil(t, after.Owner)
	assert.Equal(t, "alice", *after.Owner)
	assert.Nil(t, after.AssignmentExpiresOn)
	require.Greater(t, after.Revision, claimed.Revision)
	comments := realdaemon.FetchIssueViaHTTPWithComments(t, env, pid, ref).Comments
	require.Len(t, comments, 1)
	assert.Equal(t, "handoff to alice", comments[0].Body)
}
