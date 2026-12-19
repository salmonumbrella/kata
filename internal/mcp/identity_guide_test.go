package mcpserver

import (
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
