package issueapi_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestClaimCheck(t *testing.T) {
	for _, route := range []string{"metadata", "comments", "actions/close", "actions/claim"} {
		t.Run(route, func(t *testing.T) {
			env := testenv.New(t)
			pid := daemontest.MakeProject(t, env, "github.com/test/a", "a")
			issue := daemontest.MakeIssue(t, env, pid, "work")
			a, b := strings.Repeat("a", 64), strings.Repeat("b", 64)
			_, err := env.DB.ClaimOwner(t.Context(), db.ClaimOwnerParams{IssueID: issue.ID, Actor: "bot", Session: b, TTL: time.Hour})
			require.NoError(t, err)
			body := map[string]any{"actor": "bot", "require_claim": true}
			headers := map[string]string{}
			post := func(session string, want int) string {
				t.Helper()
				headers[api.ClaimSessionHeader] = session
				resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.IssuePathRef(pid, issue.ShortID, route), body, headers)
				require.Equal(t, want, resp.StatusCode, string(raw))
				return string(raw)
			}
			switch route {
			case "metadata":
				body["patch"] = map[string]any{"checklist": []any{}}
			case "comments":
				body["body"] = "finding"
			case "actions/close":
				body["reason"] = "wontfix"
				body["message"] = "This example is complete and no additional work is planned for this sample."
			case "actions/claim":
				delete(body, "require_claim")
				body["check"] = true
				for key, value := range map[string]any{"ttl_seconds": 60, "release": true, "force": true, "if_unowned": true} {
					body[key] = value
					post(b, 400)
					delete(body, key)
				}
			}
			post("invalid", 400)
			holder := b
			if route == "metadata" || route == "actions/claim" {
				post("", 400)
				body["actor"] = "other"
				require.Contains(t, post(b, 409), "claim_not_held")
				body["actor"] = " bot "
				holder = strings.ToUpper(b)
			}
			require.Contains(t, post(a, 409), "claim_not_held")
			if route == "comments" {
				headers["Idempotency-Key"] = "example-key"
			}
			post(holder, 200)
			switch route {
			case "metadata":
				delete(body, "require_claim")
				post(a, 200)
			case "comments":
				require.Contains(t, post(a, 200), `"changed":false`)
			case "actions/close":
				require.Contains(t, post(a, 409), "claim_not_held")
			}
		})
	}
}

func TestClaimRequireSession(t *testing.T) {
	env := testenv.New(t)
	pid := daemontest.MakeProject(t, env, "github.com/test/a", "a")
	issue := daemontest.MakeIssue(t, env, pid, "work")
	session := strings.Repeat("a", 64)
	body := map[string]any{"actor": "bot", "require_session": true}
	post := func(key string, want int) string {
		t.Helper()
		headers := map[string]string{api.ClaimSessionHeader: key, api.ClaimAttemptHeader: "attempt-one"}
		resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.IssuePathRef(pid, issue.ShortID, "actions/claim"), body, headers)
		require.Equal(t, want, resp.StatusCode, string(raw))
		return string(raw)
	}
	post(session, 400)
	body["ttl_seconds"] = 3600
	post("", 400)
	for _, flag := range []string{"force", "check", "release"} {
		body[flag] = true
		post(session, 400)
		delete(body, flag)
	}
	require.Contains(t, post(session, 409), "claim_not_held")
	body["if_unowned"] = true
	delete(body, "require_session")
	post("", 200)
	require.Contains(t, post("", 200), `"changed":false`)
	body["require_session"] = true
	require.Contains(t, post(session, 409), "already_claimed")
	delete(body, "if_unowned")
	require.Contains(t, post(session, 409), "claim_not_held")
}
