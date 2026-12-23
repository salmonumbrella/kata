package main

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/agentguide"
)

func TestIdentityGuidePlatformAndFederationPreflight(t *testing.T) {
	docs, err := os.ReadFile("../../docs/workflows/agents.md")
	require.NoError(t, err)
	require.Contains(t, string(docs), "--agent-mode=mcp")
	require.Contains(t, string(docs), "identity preflight")
	guide := agentguide.IdentityGuide
	require.Contains(t, guide, "Get-Command kata")
	require.Contains(t, guide, "command -v kata")
	require.Contains(t, guide, "kata federation enroll")
	require.NotContains(t, guide, "--hub-token-env")
	require.Contains(t, guide, "https://katatracker.com/docs/operations/remote-daemon/#identity-tokens")
	normalized := strings.Join(strings.Fields(guide), " ")
	require.Contains(t, normalized, "spoke transport")
	require.Contains(t, normalized, "On mismatch, failed authentication, unavailable endpoint or uncertainty, stop before any write.")
}
