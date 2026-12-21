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
	var claim, objection, objectionUID, replacement string
	var rebutted bool
	var examples []nativeExample
	for _, ex := range nativeExamples(t, "issues") {
		if ex.Arguments["ref"] == "spoke-project#hdr1" {
			examples = append(examples, ex)
		}
	}
	require.NotEmpty(t, examples)
	var walked []string
	for _, ex := range examples {
		data := string(mustJSON(t, ex.Arguments))
		data = strings.NewReplacer("spoke-project#hdr1", ref, "c:xbzxrq", claim, "c:r7fq2m", objection).Replace(data)
		var args map[string]any
		require.NoError(t, json.Unmarshal([]byte(data), &args))
		session := author
		kind, _ := args["kind"].(string)
		if kind == "confirm" || (kind == "refute" && args["reply_to"] == claim) {
			session = reviewer
		}
		if kind == "supersede" {
			require.True(t, rebutted, "guide must settle the refutation with an author rebuttal before superseding")
			require.Contains(t, args["body"], objection, "supersede must name the refutation")
		}
		out := callWorkflowTool(t, session, ex.Tool, args)
		walked = append(walked, ex.Tool+":"+kind)
		if ex.Tool == "kata_comment" {
			uid := out["comment"].(map[string]any)["uid"].(string)
			h := handle(uid)
			switch kind {
			case "":
				claim = h
			case "refute":
				if args["reply_to"] == claim {
					objection, objectionUID = h, uid
				} else {
					require.NotEmpty(t, objection)
					require.Equal(t, objection, args["reply_to"], "rebuttal must target the refutation")
					rebutted = true
				}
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
			if kind == "refute" && !rebutted {
				v := show()["verification"].(map[string]any)
				require.Empty(t, v["confirmed"])
				require.Len(t, v["open_refutations"], 1)
				require.Equal(t, claim, v["open_refutations"].([]any)[0].(map[string]any)["target"])
				require.Equal(t, "open", show()["issue"].(map[string]any)["status"])
			}
			if kind == "refute" && rebutted {
				v := show()["verification"].(map[string]any)
				require.Empty(t, v["open_refutations"])
				require.Len(t, v["confirmed"], 1)
				require.Equal(t, claim, v["confirmed"].([]any)[0].(map[string]any)["comment"])
				thread := callWorkflowTool(t, author, "kata_show", map[string]any{"ref": ref, "thread": claim})
				comments := thread["issue"].(map[string]any)["comments"].([]any)
				var found bool
				for _, raw := range comments {
					if raw.(map[string]any)["uid"] == objectionUID {
						found = true
					}
				}
				require.True(t, found, "original refutation must remain in the thread")
			}
		}
	}
	require.Equal(t, []string{
		"kata_comment:",
		"kata_show:",
		"kata_comment:reply",
		"kata_comment:confirm",
		"kata_comment:refute",
		"kata_show:",
		"kata_show:",
		"kata_set_metadata:",
		"kata_comment:refute",
		"kata_set_metadata:",
		"kata_comment:supersede",
	}, walked)
	require.True(t, rebutted, "guide must include an author rebuttal to the refutation")
	issue := show()["issue"].(map[string]any)
	require.Equal(t, "open", issue["status"])
	require.NotEmpty(t, objection)
	if replacement == "" {
		out := callWorkflowTool(t, author, "kata_comment", map[string]any{"ref": ref, "body": "A separate fixture export writes exactly one CSV header line.", "idempotency_key": "self-claim"})
		replacement = handle(out["comment"].(map[string]any)["uid"].(string))
	}
	callWorkflowTool(t, author, "kata_comment", map[string]any{"ref": ref, "reply_to": replacement, "kind": "confirm", "body": "I repeated the export and observed exactly one header line in the output.", "idempotency_key": "self-confirm"})
	selfConfirmed, _ := show()["verification"].(map[string]any)["confirmed"].([]any)
	for _, raw := range selfConfirmed {
		require.NotEqual(t, replacement, raw.(map[string]any)["comment"], "self-confirmation must not count")
	}
	callWorkflowTool(t, reviewer, "kata_comment", map[string]any{"ref": ref, "reply_to": replacement, "kind": "confirm", "body": "I repeated the export and observed exactly one header line in the output.", "idempotency_key": "fresh-confirm"})
	confirmed := show()["verification"].(map[string]any)["confirmed"].([]any)
	var replacementConfirmed bool
	for _, raw := range confirmed {
		if raw.(map[string]any)["comment"] == replacement {
			replacementConfirmed = true
		}
	}
	require.True(t, replacementConfirmed)
}
