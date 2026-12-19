package mcpserver

import (
	"strings"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/agentguide"
)

func TestIdentityGuideCatalog(t *testing.T) {
	require.Contains(t, SkillGuides(), "identity")
	result, output, err := (toolHandlers{}).skills(t.Context(), nil, SkillsInput{Name: "identity"})
	require.NoError(t, err)
	require.Equal(t, "identity", output.Skills[0].Name)
	guide, ok := agentguide.MCPGuide("identity")
	require.True(t, ok)
	require.Equal(t, guide, result.Content[0].(*sdkmcp.TextContent).Text)
	for _, phrase := range []string{"source=daemon", "authenticated_actor", "timed_claim_actor", "qualified", "operator", "credential"} {
		require.Contains(t, guide, phrase)
	}
}

func TestMCPOnboardingRequiresIdentityBeforeWrites(t *testing.T) {
	for _, name := range []string{"workflow", "quickstart"} {
		guide, ok := SkillMarkdown(name)
		require.True(t, ok)
		identity := strings.Index(guide, `{"name":"identity"}`)
		require.GreaterOrEqual(t, identity, 0, name)
		require.Greater(t, strings.Index(guide, "kata_create"), identity, name)
		require.Contains(t, strings.ToLower(guide[:identity+len(`{"name":"identity"}`)]), "before")
	}
}
