package mcpserver

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/agentguide"
)

func TestIdentityMCPIsShellFreeAndDirectGuidesRequireIt(t *testing.T) {
	guide, ok := SkillMarkdown("identity")
	require.True(t, ok)
	require.NotContains(t, guide, "command -v kata")
	require.Contains(t, guide, "kata_load_system")
	require.Contains(t, guide, "kata_load_projects")
	for _, phrase := range []string{"authenticated_actor", "timed_claim_actor", "qualified", "operator", "credential", "bootstrap", "--enable-token-admin", "daemon mount"} {
		require.Contains(t, guide, phrase)
	}
	require.Contains(t, strings.Join(strings.Fields(guide), " "), "On mismatch, failed authentication, unavailable endpoint or uncertainty, stop before any write.")
	for _, name := range []string{"workflow", "quickstart"} {
		text, ok := SkillMarkdown(name)
		require.True(t, ok, name)
		identity := strings.Index(text, `{"name":"identity"}`)
		require.GreaterOrEqual(t, identity, 0, name)
		require.Greater(t, strings.Index(text, "kata_create"), identity, name)
		require.Contains(t, strings.ToLower(text[:identity+len(`{"name":"identity"}`)]), "before")
	}
	cron, ok := SkillMarkdown("cron")
	require.True(t, ok)
	require.Equal(t, 1, strings.Count(cron, `{"name":"identity"}`))
	require.Less(t, strings.Index(cron, `{"name":"identity"}`), strings.Index(cron, "# Author cron jobs"))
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
