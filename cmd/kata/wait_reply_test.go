package main

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/notification"
)

func TestWaitReplyInitialSlotIsBaseline(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	t.Setenv("KATA_INBOX_USER", "reader")
	issue, _, e := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: pid, Title: "Existing reply", Author: "worker"})
	require.NoError(t, e)
	_, e = env.DB.PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{IssueID: issue.ID, Actor: "worker", Patch: map[string]jsontext.Value{"notify.cmVhZGVy": jsontext.Value(`{"from":"worker","message":"old","re":"old"}`)}})
	require.NoError(t, e)
	_, _, e = runCLIWithErr(t, env, dir, "wait", issue.ShortID, "--until", "reply", "--poll-interval", waitFastPoll, "--timeout", "200ms")
	_ = requireCLIError(t, e, ExitWaitTimeout)
}

func TestWaitReplyDiscoveryTimeoutUsesWaitDeadline(t *testing.T) {
	stdout, err := runWaitReplyDiscoveryUntilContextDone(t, time.Second, 0)
	_ = requireCLIError(t, err, ExitWaitTimeout)

	result := parseWaitJSON(t, stdout)
	require.True(t, result.TimedOut)
	require.Equal(t, []string{"example-project#abcd"}, result.Pending)
}

func TestWaitReplyDiscoveryParentDeadlineIsNotWaitTimeout(t *testing.T) {
	_, err := runWaitReplyDiscoveryUntilContextDone(t, 4*time.Second, 2*time.Second)
	require.Error(t, err)
	if cliErr, ok := errors.AsType[*cliError](err); ok {
		require.NotEqual(t, ExitWaitTimeout, cliErr.ExitCode)
	}
}

func runWaitReplyDiscoveryUntilContextDone(t *testing.T, waitTimeout, parentTimeout time.Duration) (string, error) {
	t.Helper()
	var instanceRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/projects/resolve":
			_, _ = w.Write([]byte(`{"project":{"id":1,"name":"example-project"}}`))
		case "/api/v1/instance":
			instanceRequests.Add(1)
			<-r.Context().Done()
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("KATA_AUTHOR", "")
	t.Setenv("KATA_TEAMMATE", "")
	t.Setenv("KATA_INBOX_USER", "")

	ctx := contextWithBaseURL(t.Context(), server.URL)
	if parentTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, parentTimeout)
		t.Cleanup(cancel)
	}
	resetFlags(t)
	stdout, _, err := executeRootCapture(t, ctx,
		"--json", "wait", "example-project#abcd", "--until", "reply",
		"--timeout", waitTimeout.String(), "--poll-interval", "10ms")
	require.Equal(t, int32(1), instanceRequests.Load(), "the test must reach instance discovery")
	return stdout, err
}

// The first successful poll establishes the baseline; a startup 503 and a
// mutation of another inbox must not satisfy a reply wait.
func TestWaitReplyTransientBaselineAndRecipientIsolation(t *testing.T) {
	var polls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/projects/resolve":
			_, _ = w.Write([]byte(`{"project":{"id":1,"name":"example-project"}}`))
		case strings.HasPrefix(r.URL.Path, "/api/v1/projects/1/issues/"):
			n := polls.Add(1)
			if n == 1 {
				w.WriteHeader(503)
				_, _ = w.Write([]byte(`{"error":{"code":"internal","message":"restarting"}}`))
				return
			}
			slot := `{"from":"worker","message":"old","re":"finding"}`
			if n >= 4 {
				slot = `{"from":"worker","message":"new","kind":"reply","re":"01ARZ3NDEKTSV4RRFFQ69G5FAV"}`
			}
			_, _ = fmt.Fprintf(w, `{"issue":{"short_id":"abcd","status":"open","metadata":{"notify.cmVhZGVy":%s,"notify.b3RoZXI":{"message":"poll %d"}}}}`, slot, n)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	resetFlags(t)
	t.Setenv("KATA_INBOX_USER", "reader")
	stdout, _, err := executeRootCapture(t, contextWithBaseURL(t.Context(), server.URL), "--json", "wait", "example-project#abcd", "--until", "reply", "--timeout", "5s", "--poll-interval", "25ms")
	require.NoError(t, err)
	require.Equal(t, int32(4), polls.Load())
	var out struct {
		Results []map[string]any `json:"results"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &out))
	require.Len(t, out.Results, 1)
	require.Subset(t, out.Results[0], map[string]any{
		"reason": "reply", "cleared": false, "from": "worker", "kind": "reply", "re": "01ARZ3NDEKTSV4RRFFQ69G5FAV",
	})
}

func requireWaitResultJSON(t *testing.T, result waitResult, want string) {
	t.Helper()
	raw, err := json.Marshal(result)
	require.NoError(t, err)
	require.JSONEq(t, fmt.Sprintf(`{"ref":"","waited_ms":%d,%s}`, result.WaitedMs, want), string(raw))
}

func TestWaitReplyResultJSON(t *testing.T) {
	deadline, err := notification.MarshalSystem(notification.Deadline, "2026-09-16")
	require.NoError(t, err)
	answer, err := notification.LinkValue(notification.Identity{Actor: "worker", Teammate: "review"}, "01ARZ3NDEKTSV4RRFFQ69G5FAV", "reply")
	require.NoError(t, err)
	for _, tc := range []struct {
		name string
		slot jsontext.Value
		want string
	}{
		{"removed", nil, `"cleared":true`},
		{"null", jsontext.Value(`null`), `"cleared":true`},
		{"manual", jsontext.Value(`{"from":"worker","message":"check","re":"finding"}`), `"cleared":false,"from":"worker","re":"finding"`},
		{"deadline", deadline, `"cleared":false,"from":"system","kind":"deadline_on"`},
		{"teammate", answer, `"cleared":false,"from":"worker","teammate":"review","kind":"reply","re":"01ARZ3NDEKTSV4RRFFQ69G5FAV"`},
		{"malformed", jsontext.Value(`42`), `"cleared":false`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := waitRun{mode: waitReply, start: time.Now()}
			target := &waitTarget{state: targetPending, replyKey: notification.MetadataKey("reader")}
			require.False(t, evalTarget(run, target, issueState{status: "open", reply: jsontext.Value(`{"message":"old"}`)}, ""))
			require.True(t, evalTarget(run, target, issueState{status: "open", reply: tc.slot}, ""))
			requireWaitResultJSON(t, target.result, `"reason":"reply",`+tc.want)
		})
	}

	target := &waitTarget{state: targetPending}
	run := waitRun{mode: waitAttention, start: time.Now()}
	require.True(t, evalTarget(run, target, issueState{status: "open", attention: "stuck", reply: answer}, ""))
	requireWaitResultJSON(t, target.result, `"reason":"attention","attention":"stuck"`)
}

func TestWaitReplyExplicitActorOverridesAuthenticatedActor(t *testing.T) {
	var polls atomic.Int32
	authenticatedKey := notification.MetadataKey("authenticated-user")
	requestedKey := notification.MetadataKey("requested-user")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/projects/resolve":
			_, _ = w.Write([]byte(`{"project":{"id":1,"name":"example-project"}}`))
		case r.URL.Path == "/api/v1/instance":
			_, _ = w.Write([]byte(`{"auth":{"actor":"authenticated-user"}}`))
		case strings.HasPrefix(r.URL.Path, "/api/v1/projects/1/issues/"):
			poll := polls.Add(1)
			requestedReply := `{"message":"before"}`
			if poll >= 2 {
				requestedReply = `{"message":"after"}`
			}
			_, _ = fmt.Fprintf(w,
				`{"issue":{"short_id":"abcd","status":"open","metadata":{%q:{"message":"stable"},%q:%s}}}`,
				authenticatedKey, requestedKey, requestedReply)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("KATA_INBOX_USER", "")
	t.Setenv("KATA_TEAMMATE", "")
	t.Setenv("KATA_AUTHOR", "")
	t.Setenv("KATA_HTTP_TIMEOUT", "")
	resetFlags(t)
	stdout, _, err := executeRootCapture(t, contextWithBaseURL(t.Context(), server.URL),
		"--as", "requested-user", "--json", "wait", "example-project#abcd", "--until", "reply",
		"--timeout", "250ms", "--poll-interval", "10ms")
	require.NoError(t, err)
	require.GreaterOrEqual(t, polls.Load(), int32(2))
	result := parseWaitJSON(t, stdout)
	require.Len(t, result.Results, 1)
	require.Equal(t, "reply", result.Results[0].Reason)
}

func TestWaitReplyJoinAndClosedCompletion(t *testing.T) {
	for _, join := range []waitJoin{joinAny, joinAll} {
		t.Run(fmt.Sprint(join), func(t *testing.T) {
			run := waitRun{mode: waitReply, join: join, start: time.Now()}
			targets := []*waitTarget{{state: targetPending}, {state: targetPending}}
			for _, target := range targets {
				require.False(t, evalTarget(run, target, issueState{status: "open"}, ""))
			}
			require.True(t, evalTarget(run, targets[0], issueState{status: "open", reply: jsontext.Value(`{"message":"reply","from":"worker"}`)}, ""))
			require.Equal(t, join == joinAny, waitComplete(targets, join))
			require.False(t, evalTarget(run, targets[0], issueState{status: "open"}, ""))
			require.True(t, evalTarget(run, targets[1], issueState{status: "closed", reply: jsontext.Value(`{"from":"other"}`)}, ""))
			requireWaitResultJSON(t, targets[1].result, `"reason":"closed"`)
			requireWaitResultJSON(t, targets[0].result, `"reason":"reply","cleared":false,"from":"worker"`)
			require.True(t, waitComplete(targets, join))
		})
	}
}

// Delivery keys a teammate's slot by the trimmed actor. A wait that infers
// its inbox from an actor with surrounding spaces must watch the same slot.
func TestWaitReplyInfersNormalizedTeammateInbox(t *testing.T) {
	var polls atomic.Int32
	deliveredKey := notification.MetadataKey("worker/review")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/projects/resolve":
			_, _ = w.Write([]byte(`{"project":{"id":1,"name":"example-project"}}`))
		case r.URL.Path == "/api/v1/instance":
			_, _ = w.Write([]byte(`{"auth":{}}`))
		case strings.HasPrefix(r.URL.Path, "/api/v1/projects/1/issues/"):
			metadata := `{}`
			if polls.Add(1) >= 2 {
				metadata = fmt.Sprintf(`{%q:{"from":"reviewer","message":"latest: reply c:abc123 by reviewer","re":"reply","kind":"reply"}}`, deliveredKey)
			}
			_, _ = fmt.Fprintf(w, `{"issue":{"short_id":"abcd","status":"open","metadata":%s}}`, metadata)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("KATA_INBOX_USER", "")
	t.Setenv("KATA_TEAMMATE", "")
	t.Setenv("KATA_AUTHOR", "")
	resetFlags(t)
	stdout, _, err := executeRootCapture(t, contextWithBaseURL(t.Context(), server.URL),
		"--as", "worker ", "--teammate", "review", "--json", "wait", "example-project#abcd", "--until", "reply",
		"--timeout", "2s", "--poll-interval", "10ms")
	require.NoError(t, err)
	result := parseWaitJSON(t, stdout)
	require.Len(t, result.Results, 1)
	require.Equal(t, "reply", result.Results[0].Reason)
}
