package issuecmd

import (
	"encoding/json/v2"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
)

const (
	assignPath        = fakeProjectPath + "/issues/abc4/actions/assign"
	unassignPath      = fakeProjectPath + "/issues/abc4/actions/unassign"
	assignCommentPath = fakeProjectPath + "/issues/abc4/comments"
)

func newOwnershipDaemon(t *testing.T) *clitest.FakeDaemon {
	d := newBoundFakeDaemon(t)
	d.Respond("POST "+assignPath, fakeMutation(fakeIssue("abc4", "fix login", func(i *api.IssueOut) { i.Owner = new("alice") })))
	d.Respond("POST "+unassignPath, fakeMutation(fakeIssue("abc4", "fix login")))
	return d
}

func TestAssignmentOutput(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"assign", "abc4", "alice"}, "example-project#abc4 assigned to alice\n"},
		{[]string{"--quiet", "assign", "abc4", "alice"}, ""},
		{[]string{"--agent", "assign", "abc4", "alice"}, "OK assign example-project#abc4 changed=true\nIssue: example-project#abc4 \"fix login\"\nStatus: open\nOwner: alice\n"},
		{[]string{"unassign", "abc4"}, "example-project#abc4 unassigned\n"},
		{[]string{"--quiet", "unassign", "abc4"}, ""},
		{[]string{"--agent", "unassign", "abc4"}, "OK unassign example-project#abc4 changed=true\nIssue: example-project#abc4 \"fix login\"\nStatus: open\nOwner-Cleared: true\n"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			assert.Equal(t, tc.want, newOwnershipDaemon(t).Output(tc.args...))
		})
	}
	t.Run("json", func(t *testing.T) {
		var got struct {
			Issue   map[string]any `json:"issue"`
			Changed bool           `json:"changed"`
		}
		require.NoError(t, json.Unmarshal([]byte(newOwnershipDaemon(t).Output("--json", "assign", "abc4", "alice")), &got))
		assert.Equal(t, "alice", got.Issue["owner"])
		assert.True(t, got.Changed)
	})
}

// The comment is a second request, sent only after the owner changed.
func TestAssignmentRequests(t *testing.T) {
	for _, tc := range []struct {
		args    []string
		path    string
		body    map[string]any
		comment string
	}{
		{[]string{"assign", "abc4", "alice"}, assignPath, map[string]any{"actor": "tester", "owner": "alice"}, ""},
		{[]string{"assign", "abc4", "alice", "--comment", "owns the auth area"}, assignPath, map[string]any{"actor": "tester", "owner": "alice"}, "owns the auth area"},
		{[]string{"unassign", "abc4"}, unassignPath, map[string]any{"actor": "tester"}, ""},
		{[]string{"unassign", "abc4", "--expect-owner", " alice ", "--comment", "rolling off"}, unassignPath, map[string]any{"actor": "tester", "expected_owner": "alice"}, "rolling off"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			d := newOwnershipDaemon(t)
			if tc.comment != "" {
				d.Handle("POST "+assignCommentPath, func(w http.ResponseWriter, _ *http.Request) {
					assert.Len(t, d.Requests("POST", tc.path), 1, "the comment must follow the owner change")
					clitest.WriteJSON(w, http.StatusOK, api.CommentResponse{}.Body)
				})
			}
			d.Output(append([]string{"--as", "tester"}, tc.args...)...)
			var body map[string]any
			d.Request("POST", tc.path).Decode(t, &body)
			assert.Equal(t, tc.body, body)
			if tc.comment != "" {
				var comment map[string]any
				d.Request("POST", assignCommentPath).Decode(t, &comment)
				assert.Equal(t, map[string]any{"actor": "tester", "body": tc.comment}, comment)
			}
		})
	}
}

// The fake daemon fails the test if the command still sends the comment.
func TestUnassign_ExpectOwnerMismatchDoesNotAppendComment(t *testing.T) {
	d := newBoundFakeDaemon(t)
	d.RespondStatus("POST "+unassignPath, http.StatusConflict, fakeError(http.StatusConflict, "owner_mismatch", "owner is agent-b, not agent-a"))

	_, _, err := d.Run("--as", "tester", "unassign", "abc4", "--expect-owner", "agent-a", "--comment", "release if unchanged")

	cliErr := clitest.RequireCLIError(t, err, cli.ExitConflict)
	assert.Equal(t, "owner_mismatch", cliErr.Code)
	assert.Equal(t, "owner is agent-b, not agent-a", cliErr.Message)
	var body api.UnassignRequest
	d.Request("POST", unassignPath).Decode(t, &body.Body)
	require.NotNil(t, body.Body.ExpectedOwner)
	assert.Equal(t, "agent-a", *body.Body.ExpectedOwner)
}

func TestUnassign_BlankExpectOwnerIsValidationError(t *testing.T) {
	for _, expected := range []string{"", "   "} {
		t.Run("value="+expected, func(t *testing.T) {
			_, _, err := clitest.NewFakeDaemon(t).Run("unassign", "abc4", "--expect-owner", expected)
			assert.Equal(t, "--expect-owner must not be empty", clitest.RequireCLIError(t, err, cli.ExitValidation).Message)
		})
	}
}

func TestAssignIfMatchHeader(t *testing.T) {
	for _, revision := range []string{"7", "rev-7"} {
		t.Run(revision, func(t *testing.T) {
			d := newOwnershipDaemon(t)
			d.Output("assign", "abc4", "alice", "--if-match", revision)
			assert.Equal(t, `"rev-7"`, d.Request(http.MethodPost, assignPath).Header.Get("If-Match"))
		})
	}
}

func TestAssignIfMatchConflictSkipsComment(t *testing.T) {
	d := newBoundFakeDaemon(t)
	d.RespondStatus("POST "+assignPath, http.StatusPreconditionFailed, fakeError(http.StatusPreconditionFailed, "revision_conflict", "issue revision is 8"))
	_, _, err := d.Run("assign", "abc4", "alice", "--if-match", "7", "--comment", "handoff if unchanged")
	assert.Equal(t, "revision_conflict", clitest.RequireCLIError(t, err, cli.ExitConfirm).Code)
	assert.Equal(t, `"rev-7"`, d.Request(http.MethodPost, assignPath).Header.Get("If-Match"))
	assert.Empty(t, d.Requests(http.MethodPost, assignCommentPath))
}

func TestAssignIfMatchRequiresCompatibleDaemon(t *testing.T) {
	for _, version := range []string{"0.74.0", "", "invalid"} {
		t.Run(version, func(t *testing.T) {
			d := newBoundFakeDaemon(t, withAPIVersion(version))
			_, _, err := d.Run("assign", "abc4", "alice", "--if-match", "7", "--comment", "handoff if unchanged")
			assert.Equal(t, "daemon_api_too_old", clitest.RequireCLIError(t, err, cli.ExitValidation).Code)
			assert.Empty(t, d.Requests(http.MethodPost, assignPath))
			assert.Empty(t, d.Requests(http.MethodPost, assignCommentPath))
		})
	}
	d := newBoundFakeDaemon(t, withAPIVersion("0.74.0"))
	d.Respond("POST "+assignPath, fakeMutation(fakeIssue("abc4", "fix login", func(i *api.IssueOut) { i.Owner = new("alice") })))
	d.Output("assign", "abc4", "alice")
	assert.Empty(t, d.Request(http.MethodPost, assignPath).Header.Get("If-Match"))
}

func TestAssignIfMatchInvalid(t *testing.T) {
	for _, revision := range []string{"", "  ", "not-a-revision", "-1"} {
		t.Run(revision, func(t *testing.T) {
			d := clitest.NewFakeDaemon(t)
			_, _, err := d.Run("assign", "abc4", "alice", "--if-match", revision)
			assert.Contains(t, clitest.RequireCLIError(t, err, cli.ExitValidation).Message, "--if-match")
			assert.Empty(t, d.Requests(http.MethodPost, assignPath))
		})
	}
}
