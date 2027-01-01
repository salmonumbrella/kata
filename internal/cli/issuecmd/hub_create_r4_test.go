package issuecmd

import (
	"bytes"
	"encoding/json/v2"
	"net/http"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
)

func TestHubCreateCLIPendingBudget(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout string
		want    string
	}{
		{"default", "", "hub_create_pending"},
		{"explicit_short", "3s", "create_outcome_unknown"},
		{"explicit_long", "40s", "hub_create_pending"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("KATA_HTTP_TIMEOUT", tc.timeout)
			synctest.Test(t, func(t *testing.T) {
				d := newBoundFakeDaemon(t)
				const path = fakeProjectPath + "/issues:via-hub"
				pending := api.JSONMap{
					"sent": true, "pending": true, "reused": false,
					"issue_uid": fakeUID("abc4"), "event_uid": fakeUID("evt1"),
					"project_uid": fakeUID("prj1"),
				}
				reply := fakeError(http.StatusServiceUnavailable, "hub_create_pending", "Root confirmed the issue. Replication is pending.")
				reply.Error.Data = pending
				d.Handle("POST "+path, func(w http.ResponseWriter, r *http.Request) {
					// Model four seconds of root dispatch followed by the
					// spoke's two-second passive observation window.
					for _, delay := range []time.Duration{4 * time.Second, 2 * time.Second} {
						select {
						case <-r.Context().Done():
							return
						case <-time.After(delay):
						}
					}
					clitest.WriteJSON(w, http.StatusServiceUnavailable, reply)
				})
				_, _, err := d.Run("--as", "tester", "create", "Prepare inventory", "--via-hub", "--idempotency-key", "inventory-r4")
				var got *cli.Error
				require.ErrorAs(t, err, &got)
				require.Equal(t, tc.want, got.Code)
				req := d.Request(http.MethodPost, path)
				budget, err := strconv.Atoi(req.Header.Get(api.RequestTimeoutHeader))
				require.NoError(t, err)
				switch tc.timeout {
				case "":
					require.Greater(t, budget, 14000)
					require.LessOrEqual(t, budget, 25000)
				case "3s":
					require.Positive(t, budget)
					require.LessOrEqual(t, budget, 3000)
				case "40s":
					require.Greater(t, budget, 25000)
					require.LessOrEqual(t, budget, 40000)
				}
				if tc.want == "hub_create_pending" {
					want, err := json.Marshal(pending)
					require.NoError(t, err)
					require.JSONEq(t, string(want), string(got.Data))
				} else {
					require.Empty(t, got.Data)
				}
				require.Empty(t, d.Requests(http.MethodPost, fakeIssuesPath))
				require.Empty(t, d.Requests(http.MethodPost, createPath))
			})
		})
	}
}

func TestHubCreateCLIOrdinaryBudget(t *testing.T) {
	t.Setenv("KATA_HTTP_TIMEOUT", "")
	d := newBoundFakeDaemon(t)
	d.Respond("POST "+createPath, fakeMutation(fakeIssue("abc4", "Prepare inventory")))
	d.Output("--as", "tester", "create", "Prepare inventory", "--idempotency-key", "ordinary-r4")
	budget, err := strconv.Atoi(d.Request(http.MethodPost, createPath).Header.Get(api.RequestTimeoutHeader))
	require.NoError(t, err)
	require.Positive(t, budget)
	require.LessOrEqual(t, budget, int(cli.DefaultHTTPTimeout.Milliseconds()))
	require.Empty(t, d.Requests(http.MethodPost, fakeProjectPath+"/issues:via-hub"))
}

func TestHubCreateCLIReceiverProject(t *testing.T) {
	const local = "inventory-local"
	const root = "inventory-root"
	const path = fakeProjectPath + "/issues:via-hub"
	for _, disposition := range []string{"fresh", "reused"} {
		for _, mode := range []string{"human", "agent", "quiet", "json"} {
			t.Run(disposition+"/"+mode, func(t *testing.T) {
				d := newFakeDaemon(t)
				respondResolve(d, local)
				var reply api.MutationResponse
				issue := fakeStoredIssue("abc4", "Prepare inventory")
				event := fakeEvent(issue)
				event.UID = fakeUID("evt1")
				event.Type = "issue.created"
				event.ProjectName = root
				event.IssueUID = &issue.UID
				event.Payload = `{"idempotency_key":"inventory-r4"}`
				reply.Body.Issue = issue
				reply.Body.Reused = disposition == "reused"
				reply.Body.Changed = !reply.Body.Reused
				if reply.Body.Reused {
					reply.Body.OriginalEvent = event
				} else {
					reply.Body.Event = event
				}
				d.Respond("POST "+path, reply)
				args := []string{"--as", "tester", "--project", "inventory-alias", "create", "Prepare inventory", "--via-hub", "--idempotency-key", "inventory-r4"}
				if mode != "human" {
					args = append(args, "--"+mode)
				}
				out := d.Output(args...)
				switch mode {
				case "human":
					require.Equal(t, "inventory-local#abc4 Prepare inventory [open]\n", out)
				case "quiet":
					require.Equal(t, "inventory-local#abc4\n", out)
				case "agent":
					suffix := ""
					if reply.Body.Reused {
						suffix = " reused=true changed=false"
					}
					require.Equal(t, "OK create inventory-local#abc4"+suffix+"\nIssue: inventory-local#abc4 \"Prepare inventory\"\nStatus: open\n", out)
				case "json":
					var expected bytes.Buffer
					require.NoError(t, cli.EmitJSON(&expected, reply.Body))
					require.JSONEq(t, expected.String(), out)
					var decoded api.MutationResponse
					require.NoError(t, json.Unmarshal([]byte(out), &decoded.Body))
					got := decoded.Body.Event
					if reply.Body.Reused {
						got = decoded.Body.OriginalEvent
					}
					require.NotNil(t, got)
					require.Equal(t, root, got.ProjectName)
					require.Equal(t, event.UID, got.UID)
					require.Equal(t, event.Payload, got.Payload)
					require.Equal(t, "abc4", decoded.Body.Issue.ShortID)
				}
				require.Len(t, d.Requests(http.MethodPost, "/api/v1/projects/resolve"), 1)
				require.Len(t, d.Requests(http.MethodPost, path), 1)
				require.Empty(t, d.Requests(http.MethodPost, fakeIssuesPath))
			})
		}
	}
}
