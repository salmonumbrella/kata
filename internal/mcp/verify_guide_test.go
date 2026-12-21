package mcpserver

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/testenv"
	kataclient "go.kenn.io/kata/pkg/client"
)

// The published examples must carry real handles through a disputed finding.
func TestNativeVerifyFinding(t *testing.T) {
	env := testenv.New(t)
	_, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	client, err := kataclient.NewWithHTTPClient(env.URL, env.HTTP)
	require.NoError(t, err)
	author := connectTestServerWithOptions(t, Options{Client: client, Scope: NewAllScope(), Actor: "example-agent", Version: "test"})
	reviewer := connectTestServerWithOptions(t, Options{Client: client, Scope: NewAllScope(), Actor: "reviewer-agent", Version: "test"})
	created := callWorkflowTool(t, author, "kata_create", map[string]any{"project": "spoke-project", "title": "CSV finding", "idempotency_key": "finding"})
	ref := created["issue"].(map[string]any)["ref"].(string)
	show := func() map[string]any { return callWorkflowTool(t, author, "kata_show", map[string]any{"ref": ref}) }
	handle := func(uid string) string {
		comments := show()["issue"].(map[string]any)["comments"].([]any)
		for _, raw := range comments {
			c := raw.(map[string]any)
			if c["uid"] == uid {
				return c["handle"].(string)
			}
		}
		t.Fatalf("comment %s missing", uid)
		return ""
	}
	var claim, objection, replacement string
	var seen int
	for _, ex := range nativeExamples(t, "issues") {
		if ex.Arguments["ref"] != "spoke-project#hdr1" {
			continue
		}
		data := string(mustJSON(t, ex.Arguments))
		data = strings.NewReplacer("spoke-project#hdr1", ref, "c:xbzxrq", claim, "c:r7fq2m", objection).Replace(data)
		var args map[string]any
		require.NoError(t, json.Unmarshal([]byte(data), &args))
		session := author
		kind, _ := args["kind"].(string)
		if kind == "confirm" || kind == "refute" {
			session = reviewer
		}
		out := callWorkflowTool(t, session, ex.Tool, args)
		seen++
		if ex.Tool == "kata_comment" {
			h := handle(out["comment"].(map[string]any)["uid"].(string))
			switch kind {
			case "":
				claim = h
			case "refute":
				objection = h
			case "supersede":
				replacement = h
			}
			if kind == "confirm" {
				v := show()["verification"].(map[string]any)
				require.Len(t, v["confirmed"], 1)
				entry := v["confirmed"].([]any)[0].(map[string]any)
				require.Equal(t, claim, entry["comment"])
				require.Equal(t, json.Number("1"), entry["confirmations"])
			}
			if kind == "refute" {
				v := show()["verification"].(map[string]any)
				require.Empty(t, v["confirmed"])
				require.Len(t, v["open_refutations"], 1)
				require.Equal(t, claim, v["open_refutations"].([]any)[0].(map[string]any)["target"])
				require.Equal(t, "open", show()["issue"].(map[string]any)["status"])
			}
		}
	}
	require.Equal(t, 9, seen)
	issue := show()["issue"].(map[string]any)
	require.Equal(t, "open", issue["status"])
	require.Equal(t, "needs-human", issue["metadata"].(map[string]any)["work.attention"])
	require.NotEmpty(t, objection)
	callWorkflowTool(t, author, "kata_comment", map[string]any{"ref": ref, "reply_to": replacement, "kind": "confirm", "body": "I repeated the export and observed exactly one header line in the output.", "idempotency_key": "self-confirm"})
	require.Empty(t, show()["verification"].(map[string]any)["confirmed"])
	callWorkflowTool(t, reviewer, "kata_comment", map[string]any{"ref": ref, "reply_to": replacement, "kind": "confirm", "body": "I repeated the export and observed exactly one header line in the output.", "idempotency_key": "fresh-confirm"})
	confirmed := show()["verification"].(map[string]any)["confirmed"].([]any)
	require.Len(t, confirmed, 1)
	require.Equal(t, replacement, confirmed[0].(map[string]any)["comment"])
}

func TestNativeVerifyFindingRebuttal(t *testing.T) {
	env := testenv.New(t)
	_, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	client, err := kataclient.NewWithHTTPClient(env.URL, env.HTTP)
	require.NoError(t, err)
	author := connectTestServerWithOptions(t, Options{Client: client, Scope: NewAllScope(), Actor: "example-agent", Version: "test"})
	reviewer := connectTestServerWithOptions(t, Options{Client: client, Scope: NewAllScope(), Actor: "reviewer-agent", Version: "test"})
	created := callWorkflowTool(t, author, "kata_create", map[string]any{"project": "spoke-project", "title": "Rebuttal finding", "idempotency_key": "rebuttal-issue"})
	ref := created["issue"].(map[string]any)["ref"].(string)
	show := func() map[string]any { return callWorkflowTool(t, author, "kata_show", map[string]any{"ref": ref}) }
	handle := func(uid string) string {
		for _, raw := range show()["issue"].(map[string]any)["comments"].([]any) {
			c := raw.(map[string]any)
			if c["uid"] == uid {
				return c["handle"].(string)
			}
		}
		t.Fatalf("comment %s missing", uid)
		return ""
	}
	claimOut := callWorkflowTool(t, author, "kata_comment", map[string]any{"ref": ref, "body": "The fixture export produces one header line and no data rows.", "idempotency_key": "claim"})
	claim := handle(claimOut["comment"].(map[string]any)["uid"].(string))
	objectionOut := callWorkflowTool(t, reviewer, "kata_comment", map[string]any{"ref": ref, "reply_to": claim, "kind": "refute", "body": "My export produced two header lines with the trailing newline fixture.", "idempotency_key": "objection"})
	objection := handle(objectionOut["comment"].(map[string]any)["uid"].(string))
	callWorkflowTool(t, author, "kata_comment", map[string]any{"ref": ref, "reply_to": objection, "kind": "refute", "body": "Reran the same fixture and found the second line was from an old output file.", "idempotency_key": "rebuttal"})
	require.Empty(t, show()["verification"].(map[string]any)["open_refutations"])
	callWorkflowTool(t, reviewer, "kata_comment", map[string]any{"ref": ref, "reply_to": claim, "kind": "confirm", "body": "After removing the old file I observed one header line in the output.", "idempotency_key": "confirm"})
	confirmed := show()["verification"].(map[string]any)["confirmed"].([]any)
	require.Len(t, confirmed, 1)
	require.Equal(t, claim, confirmed[0].(map[string]any)["comment"])
}
