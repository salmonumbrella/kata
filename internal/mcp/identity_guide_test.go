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
	for _, phrase := range []string{"authenticated_actor", "timed_claim_actor", "qualified", "operator", "credential"} {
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

func TestIdentityMCPIsShellFreeAndDirectGuidesRequireIt(t *testing.T) {
	guide, ok := SkillMarkdown("identity")
	require.True(t, ok)
	require.NotContains(t, guide, "command -v kata")
	require.Contains(t, guide, "kata_load_system")
	require.Contains(t, guide, "kata_load_projects")
	for _, name := range []string{"workflow", "quickstart", "issues", "claiming", "cron"} {
		text, ok := SkillMarkdown(name)
		require.True(t, ok, name)
		require.Contains(t, text, `{"name":"identity"}`, name)
	}
	require.Contains(t, agentguide.MCPContract, `{"name":"identity"}`)
}

func TestIdentityGuideToolDiscovery(t *testing.T) {
	for _, tool := range []string{"kata.system", "kata.project_show", "kata.show", "kata.status"} {
		require.Contains(t, toolSearchGuides(tool), "identity", tool)
	}
}

func TestIdentityGuideBootstrapAndCronPreflight(t *testing.T) {
	guide, ok := SkillMarkdown("identity")
	require.True(t, ok)
	require.Contains(t, guide, "bootstrap")
	require.Contains(t, guide, "--enable-token-admin")
	require.Contains(t, guide, "daemon mount")
	cron, ok := SkillMarkdown("cron")
	require.True(t, ok)
	require.Equal(t, 1, strings.Count(cron, `{"name":"identity"}`))
	require.Less(t, strings.Index(cron, `{"name":"identity"}`), strings.Index(cron, "# Author cron jobs"))
}
