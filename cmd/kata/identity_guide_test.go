package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/agentguide"
)

func TestQuickstartIdentityGuide(t *testing.T) {
	guide, ok := agentguide.MCPGuide("identity")
	require.True(t, ok)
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
