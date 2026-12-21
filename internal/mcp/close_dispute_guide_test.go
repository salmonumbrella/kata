package mcpserver

import (
	"encoding/json"
	"strings"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/testenv"
	kataclient "go.kenn.io/kata/pkg/client"
)

// A disputed finding must be inspected before citing it to close an issue.
func TestNativeCloseDisputedFinding(t *testing.T) {
	env := testenv.New(t)
	_, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	client, err := kataclient.NewWithHTTPClient(env.URL, env.HTTP)
	require.NoError(t, err)
	author := connectTestServerWithOptions(t, Options{Client: client, Scope: NewAllScope(), Actor: "example-agent", Version: "test"})
	reviewer := connectTestServerWithOptions(t, Options{Client: client, Scope: NewAllScope(), Actor: "reviewer-agent", Version: "test"})
	created := callWorkflowTool(t, author, "kata_create", map[string]any{"project": "spoke-project", "title": "Empty harvest export", "idempotency_key": "issue"})
	ref := created["issue"].(map[string]any)["qualified_ref"].(string)
	callWorkflowTool(t, author, "kata_comment", map[string]any{"ref": ref, "body": "The empty-harvest export keeps its single header line.", "idempotency_key": "claim"})
	show := func() map[string]any { return callWorkflowTool(t, author, "kata_show", map[string]any{"ref": ref}) }
	handle := func(index int) string {
		comments := show()["issue"].(map[string]any)["comments"].([]any)
		return comments[index].(map[string]any)["handle"].(string)
	}
	claim := handle(0)
	refutationBody := "The reproduced empty export contains no header line at all, even when the output file is inspected after the export completes."
	callWorkflowTool(t, reviewer, "kata_comment", map[string]any{"ref": ref, "reply_to": claim, "kind": "refute", "body": refutationBody, "idempotency_key": "refute"})
	refutation := handle(1)

	var briefArgs, closeArgs map[string]any
	replacer := strings.NewReplacer("spoke-project#hdr1", ref, "c:xbzxrq", claim)
	for _, example := range nativeExamples(t, "closing") {
		if example.Arguments["ref"] != "spoke-project#hdr1" {
			continue
		}
		var args map[string]any
		require.NoError(t, json.Unmarshal([]byte(replacer.Replace(string(mustJSON(t, example.Arguments)))), &args))
		switch example.Tool {
		case "kata_brief":
			require.Nil(t, briefArgs)
			briefArgs = args
		case "kata_close":
			require.Nil(t, closeArgs)
			closeArgs = args
		default:
			t.Fatalf("unexpected closing example: %s", example.Tool)
		}
	}
	require.NotNil(t, briefArgs)
	require.NotNil(t, closeArgs)
	brief := callWorkflowTool(t, author, "kata_brief", briefArgs)
	comments := brief["issue"].(map[string]any)["comments"].([]any)
	require.Len(t, comments, 2)
	require.Equal(t, refutationBody, comments[1].(map[string]any)["body"])
	before := show()["issue"].(map[string]any)
	result, callErr := author.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_close", Arguments: closeArgs})
	require.NoError(t, callErr)
	require.True(t, result.IsError)
	require.Contains(t, result.Content[0].(*sdkmcp.TextContent).Text, refutation)
	after := show()["issue"].(map[string]any)
	require.Equal(t, "open", after["status"])
	require.Equal(t, before["revision"], after["revision"])
}
