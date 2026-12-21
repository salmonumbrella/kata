package main

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kit/agenthook"
)

func TestDeadlineSetsTimedDeadlineAndClearsIt(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	ref := createIssue(t, env, pid, "timed deadline issue")

	out := runCLI(t, env, dir, "deadline", ref, "2026-09-01T09:30")
	assert.Contains(t, out, "deadline_on")
	issue := fetchMetaIssueViaHTTP(t, env, pid, ref)
	require.JSONEq(t, `{"deadline_on":"2026-09-01T09:30"}`, string(issue.Issue.Metadata))

	out = runCLI(t, env, dir, "deadline", ref, "-")
	assert.Contains(t, out, "deadline_on")
	issue = fetchMetaIssueViaHTTP(t, env, pid, ref)
	require.JSONEq(t, `{}`, string(issue.Issue.Metadata))
}

func TestDeadlineAcceptsUTCInstantAndRejectsNumericOffset(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	ref := createIssue(t, env, pid, "deadline instant issue")

	runCLI(t, env, dir, "deadline", ref, "2026-09-01T16:30:00Z")
	issue := fetchMetaIssueViaHTTP(t, env, pid, ref)
	require.JSONEq(t, `{"deadline_on":"2026-09-01T16:30:00Z"}`, string(issue.Issue.Metadata))

	_, stderr, err := runCLIWithErr(t, env, dir, "deadline", ref, "2026-09-01T09:30:00-07:00")
	ce := requireCLIError(t, err, ExitValidation)
	assert.Equal(t, kindValidation, ce.Kind)
	assert.Contains(t, stderr, "invalid_metadata_value")
}

func TestDeadlineHonorsIfMatch(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	ref := createIssue(t, env, pid, "conditional deadline issue")

	_, stderr, err := runCLIWithErr(t, env, dir, "deadline", "--if-match", "rev-99", ref, "2026-09-01")
	ce := requireCLIError(t, err, ExitConfirm)
	assert.Equal(t, kindConfirm, ce.Kind)
	assert.Contains(t, stderr, "revision conflict")

	runCLI(t, env, dir, "deadline", "--if-match", "1", ref, "2026-09-01")
	issue := fetchMetaIssueViaHTTP(t, env, pid, ref)
	require.JSONEq(t, `{"deadline_on":"2026-09-01"}`, string(issue.Issue.Metadata))
}

func TestScheduleSetsTimedGateAndClearsIt(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	ref := createIssue(t, env, pid, "timed schedule issue")

	out := runCLI(t, env, dir, "schedule", ref, "2026-09-01T09:30")
	assert.Contains(t, out, "scheduled_on")
	issue := fetchMetaIssueViaHTTP(t, env, pid, ref)
	require.JSONEq(t, `{"scheduled_on":"2026-09-01T09:30"}`, string(issue.Issue.Metadata))

	out = runCLI(t, env, dir, "schedule", ref, "-")
	assert.Contains(t, out, "scheduled_on")
	issue = fetchMetaIssueViaHTTP(t, env, pid, ref)
	require.JSONEq(t, `{}`, string(issue.Issue.Metadata))
}

func TestScheduleHonorsIfMatch(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	ref := createIssue(t, env, pid, "conditional schedule issue")

	_, stderr, err := runCLIWithErr(t, env, dir, "schedule", "--if-match", "rev-99", ref, "2026-09-01")
	ce := requireCLIError(t, err, ExitConfirm)
	assert.Equal(t, kindConfirm, ce.Kind)
	assert.Contains(t, stderr, "revision conflict")

	runCLI(t, env, dir, "schedule", "--if-match", "1", ref, "2026-09-01")
	issue := fetchMetaIssueViaHTTP(t, env, pid, ref)
	require.JSONEq(t, `{"scheduled_on":"2026-09-01"}`, string(issue.Issue.Metadata))
}

func TestScheduleHubLeaseFailure(t *testing.T) {
	for _, tc := range []struct {
		status int
		repeat bool
	}{
		{status: http.StatusBadGateway},
		{status: http.StatusGatewayTimeout},
		{status: http.StatusConflict},
		{status: http.StatusBadGateway, repeat: true},
	} {
		status := tc.status
		name := http.StatusText(status)
		if tc.repeat {
			name += "/repeat start"
		}
		t.Run(name, func(t *testing.T) {
			env, dir, pid, ref := setupWorkspaceWithIssue(t, "schedule issue")
			before := fetchMetaIssueViaHTTP(t, env, pid, ref)
			var lookups atomic.Int32
			hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodGet, r.Method)
				assert.True(t, strings.HasSuffix(r.URL.Path, "/lease"), r.URL.Path)
				lookups.Add(1)
				w.WriteHeader(status)
			}))
			t.Cleanup(hub.Close)
			project, err := env.DB.ProjectByID(t.Context(), pid)
			require.NoError(t, err)
			_, err = env.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{
				ProjectID: pid, Role: db.FederationRoleSpoke, HubURL: hub.URL,
				HubProjectID: pid, HubProjectUID: project.UID,
				ReplayHorizonEventID: 1, Actor: "tester", Enabled: true, PushEnabled: true,
			})
			require.NoError(t, err)
			require.NoError(t, config.WriteFederationCredential(project.UID, config.FederationCredential{
				HubURL: hub.URL, HubProjectID: pid, Token: "claim-token", Capabilities: "claim,push",
			}))

			args := []string{"--project", project.Name, "schedule", ref, "2026-09-01"}
			if tc.repeat {
				args = append(args, "--repeat", "FREQ=WEEKLY", "--timezone", "UTC")
			}
			stdout, stderr, err := runCLIWithErr(t, env, dir, args...)
			assert.Empty(t, stdout)
			wantLookups := int32(1) // The write checks the lease once.
			if tc.repeat {
				wantLookups++ // Reading the recurrence template refreshes show status first.
			}
			assert.Equal(t, wantLookups, lookups.Load())
			assert.Equal(t, before, fetchMetaIssueViaHTTP(t, env, pid, ref))
			if status == http.StatusConflict {
				ce := requireCLIError(t, err, ExitConflict)
				assert.Equal(t, "hub_claim_failed", ce.Code)
				assert.Equal(t, kindConflict, ce.Kind)
				assert.Empty(t, ce.Data)
				return
			}
			ce := requireCLIError(t, err, ExitInternal)
			message := fmt.Sprintf("Hub lease check returned HTTP %d. Edit was not applied.", status)
			assert.Contains(t, stderr, message)
			commands, buildErr := agenthook.BuildCommand("kata", "show", "--json", "--project", project.Name, "--workspace", dir, "--", ref)
			require.NoError(t, buildErr)
			want := commands.POSIX
			if runtime.GOOS == "windows" {
				want = commands.PowerShell
			}
			assert.Contains(t, ce.Hint, want)
			assert.Contains(t, strings.ToLower(ce.Hint), "hub")
			assert.Contains(t, stderr, "hint: "+ce.Hint)

			var agent, structured bytes.Buffer
			emitAgentError(&agent, "schedule", err)
			assert.Equal(t, "ERR schedule hub_claim_failed: "+message+"\nHint: "+ce.Hint+"\n", agent.String())
			emitJSONError(&structured, err, true)
			var envelope map[string]map[string]any
			require.NoError(t, json.Unmarshal(structured.Bytes(), &envelope))
			got := envelope["error"]
			assert.Equal(t, "hub_claim_failed", got["kind"])
			assert.Equal(t, "hub_claim_failed", got["code"])
			assert.Equal(t, ce.Hint, got["hint"])
			assert.Equal(t, map[string]any{"http_status": float64(status), "applied": false}, got["data"])
		})
	}
}

func TestSchedulePreservesOtherPatchErrors(t *testing.T) {
	for _, tc := range []struct {
		code   string
		status int
		kind   errKind
	}{
		{"invalid_metadata_value", http.StatusBadRequest, kindValidation},
		{"claim_denied", http.StatusConflict, kindConflict},
		{"internal_error", http.StatusInternalServerError, kindInternal},
	} {
		t.Run(tc.code, func(t *testing.T) {
			body := fmt.Sprintf(`{"error":{"code":%q,"message":"original failure","hint":"original hint"}}`, tc.code)
			ce := metaPatchError(newRootCmd(), "abc4", tc.status, []byte(body))
			assert.Equal(t, tc.code+": original failure", ce.Message)
			assert.Equal(t, tc.code, ce.Code)
			assert.Equal(t, tc.kind, ce.Kind)
			assert.Equal(t, "original hint", ce.Hint)
			assert.Empty(t, ce.Data)
		})
	}
}
