package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/agentguide"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestQuickstartIdentityGuide(t *testing.T) {
	guide := agentguide.IdentityGuide
	for _, args := range [][]string{{"quickstart"}, {"--agent", "quickstart"}, {"--json", "quickstart"}} {
		out := string(executeRoot(t, newRootCmd(), args...))
		if args[0] == "--json" {
			var decoded struct {
				Quickstart string `json:"quickstart"`
			}
			require.NoError(t, json.Unmarshal([]byte(out), &decoded))
			out = decoded.Quickstart
		}
		require.Contains(t, out, guide)
	}
	require.NotContains(t, string(executeRoot(t, newRootCmd(), "quickstart", "--format", "contract")), guide)
}

// A client-side fallback after failed authentication must not be mistaken for
// proof of the backend identity described by the guide.
func TestIdentityGuideFailedAuthenticationFallsBack(t *testing.T) {
	env, dir := identityModeWhoamiEnv(t)
	t.Setenv("KATA_AUTH_TOKEN", "invalid-fixture-token")
	_, _, err := runCLIWithErr(t, env, dir, "projects", "show", "kata", "--json")
	require.Error(t, err)
	out := runCLI(t, env, dir, "whoami", "--as", "fixture-agent", "--json")
	var identity whoamiIdentity
	require.NoError(t, json.Unmarshal([]byte(out), &identity))
	require.Equal(t, "fixture-agent", identity.Actor)
	require.Equal(t, "flag", identity.Source)
}

func TestIdentityGuideExplicitSelectorsReadTarget(t *testing.T) {
	env, dir, _, localRef := setupWorkspaceWithIssue(t, "Local fixture")
	foreign, err := env.DB.CreateProject(t.Context(), "other-project")
	require.NoError(t, err)
	foreignRef := createIssue(t, env, foreign.ID, "Foreign fixture")
	configPath := filepath.Join(dir, ".kata.toml")
	before, err := os.ReadFile(configPath)
	require.NoError(t, err)
	for _, args := range [][]string{
		{"--project", "other-project", "show", foreignRef, "--json"},
		{"--project", "kata", "show", "other-project#" + foreignRef, "--json"},
	} {
		out := runCLI(t, env, dir, args...)
		require.Contains(t, out, "Foreign fixture")
		require.NotContains(t, out, "Local fixture")
	}
	require.Contains(t, runCLI(t, env, dir, "show", localRef, "--json"), "Local fixture")
	after, err := os.ReadFile(configPath)
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestQuickstartIdentityBeforeWrites(t *testing.T) {
	for _, args := range [][]string{{"quickstart"}, {"--agent", "quickstart"}, {"--json", "quickstart"}} {
		out := string(executeRoot(t, newRootCmd(), args...))
		if args[0] == "--json" {
			var decoded struct {
				Quickstart string `json:"quickstart"`
			}
			require.NoError(t, json.Unmarshal([]byte(out), &decoded))
			out = decoded.Quickstart
		}
		identity := strings.Index(out, "# Verify setup and effective identity")
		require.GreaterOrEqual(t, identity, 0)
		require.Greater(t, strings.Index(out, "kata create"), identity)
		require.Greater(t, strings.Index(out, "kata claim"), identity)
	}
}

func TestContractRequiresPrewriteIdentity(t *testing.T) {
	out := string(executeRoot(t, newRootCmd(), "quickstart", "--format", "contract"))
	prereq := strings.Index(out, "kata quickstart")
	require.GreaterOrEqual(t, prereq, 0)
	require.Less(t, prereq, strings.Index(out, "kata create"))
	require.Contains(t, strings.ToLower(out[:strings.Index(out, "kata create")]), "identity")
}

// This models an instruction-following client; the server does not enforce the guide.
func TestIdentityGuideMismatchAndCorrection(t *testing.T) {
	env, dir := identityModeWhoamiEnv(t)
	other, err := env.DB.CreateProject(t.Context(), "other-project")
	require.NoError(t, err)
	created, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: other.ID, Title: "Identity fixture", Author: "fixture"})
	require.NoError(t, err)
	ref := created.ShortID
	_, _, err = env.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{PlaintextToken: "second-fixture-token", Actor: "intended-agent", AdminActor: db.BootstrapActor}) //nolint:gosec // synthetic test token
	require.NoError(t, err)
	check := func() whoamiIdentity {
		t.Helper()
		require.Contains(t, runCLI(t, env, dir, "show", "other-project#"+ref, "--project", "kata", "--json"), "Identity fixture")
		var id whoamiIdentity
		require.NoError(t, json.Unmarshal([]byte(runCLI(t, env, dir, "whoami", "--json", "--as", "intended-agent")), &id))
		return id
	}
	tryClaim := func(id whoamiIdentity) bool {
		t.Helper()
		require.Contains(t, agentguide.IdentityGuide, "On mismatch")
		if id.Source != "daemon" || id.Actor != "intended-agent" {
			return false
		}
		runCLI(t, env, dir, "claim", "other-project#"+ref, "--if-unowned", "--ttl", "2h")
		return true
	}
	require.False(t, tryClaim(check()), "mismatch must stop before claim")
	issue, err := env.DB.IssueByShortID(t.Context(), other.ID, ref, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Nil(t, issue.Owner)
	t.Setenv("KATA_AUTH_TOKEN", "second-fixture-token")
	id := check()
	require.Equal(t, "daemon", id.Source)
	require.Equal(t, "intended-agent", id.Actor)
	require.True(t, tryClaim(id))
	issue, err = env.DB.IssueByShortID(t.Context(), other.ID, ref, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.NotNil(t, issue.Owner)
	require.Equal(t, "intended-agent", *issue.Owner)
}

func TestIdentityGuideFreshSetupAndBootstrap(t *testing.T) {
	guide := agentguide.IdentityGuide
	require.Contains(t, guide, "https://katatracker.com/docs/get-started/quickstart/")
	require.Contains(t, guide, "bootstrap")
	require.NotContains(t, guide, "Use kata tokens create, list or revoke")
	require.Contains(t, guide, "https://katatracker.com/docs/operations/remote-daemon/#identity-tokens")
}

func TestIdentityGuideBootstrapCreatesFirstToken(t *testing.T) {
	require.Contains(t, agentguide.IdentityGuide, "CLI bootstrap token administration")
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-fixture"), testenv.WithRequireTokenIdentity())
	out := requireCmdOutput(t, env, "tokens", "create", "--actor", "fixture-agent")
	token := extractTokenPlaintext(t, out)
	resolved, err := env.DB.ResolveAPIToken(t.Context(), token)
	require.NoError(t, err)
	require.Equal(t, "fixture-agent", resolved.Actor)
}
