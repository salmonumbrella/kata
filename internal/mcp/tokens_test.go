package mcpserver

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/testenv"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kit/safefileio"
)

func TestScopedTokenToolWritesProtectedFileWithoutReturningPlaintext(t *testing.T) {
	for _, historical := range []bool{false, true} {
		name := "current"
		if historical {
			name = "historical"
		}
		t.Run(name, func(t *testing.T) { checkScopedTokenToolProtectedFile(t, historical) })
	}
}

func checkScopedTokenToolProtectedFile(t *testing.T, historical bool) {
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "kata_db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	root, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: project.ID, Title: "Delegated work", Author: "coordinator",
	})
	require.NoError(t, err)
	issueRef := project.Name + "#" + root.ShortID
	if historical {
		target, err := store.CreateProject(t.Context(), "destination-project")
		require.NoError(t, err)
		root, _ = historicalOutputMove(t, store, project, target, root)
		project = target
	}
	daemonServer := daemon.NewServer(daemon.ServerConfig{
		DB: store, StartedAt: time.Now().UTC(),
		Auth: config.AuthConfig{Token: "bootstrap-token", RequireTokenIdentity: true},
	})
	t.Cleanup(func() { require.NoError(t, daemonServer.Close()) })
	httpServer := httptest.NewServer(daemonServer.Handler())
	t.Cleanup(httpServer.Close)
	client, err := kataclient.NewWithBearer(t.Context(), httpServer.URL, "bootstrap-token")
	require.NoError(t, err)
	session := connectTestServerWithOptions(t, Options{
		Client: client, Scope: NewAllScope(), EnableTokenAdmin: true,
		Actor: "coordinator", Version: "test-version",
	})
	dir := t.TempDir()
	require.NoError(t, safefileio.EnsurePrivateDir(dir))
	tokenPath := filepath.Join(dir, "worker.token")

	output := callAdministrationTool(t, session, "kata_token_create", map[string]any{
		"token_actor":        "worker-a",
		"name":               "remote-worktree",
		"issue":              issueRef,
		"expires_in_seconds": 3600,
		"token_file":         tokenPath,
	})

	require.NotContains(t, output, "token")
	require.Equal(t, testenv.PhysicalPath(t, tokenPath), output["token_file"])
	require.Equal(t, project.Name+"#"+root.ShortID, output["issue"])
	record := output["record"].(map[string]any)
	require.Equal(t, "worker-a", record["actor"])
	scope := record["scope"].(map[string]any)
	require.Equal(t, "issue_subtree", scope["kind"])
	require.Equal(t, project.UID, scope["project_uid"])
	require.Equal(t, root.UID, scope["root_issue_uid"])
	require.NotEmpty(t, record["expires_at"])

	secret, err := os.ReadFile(tokenPath) //nolint:gosec // tokenPath is a test-owned temporary path.
	require.NoError(t, err)
	plaintext := strings.TrimSpace(string(secret))
	require.True(t, strings.HasPrefix(plaintext, "kata_"))
	encoded := string(mustJSON(t, output))
	require.NotContains(t, encoded, plaintext)
	resolved, err := store.ResolveAPIToken(t.Context(), plaintext)
	require.NoError(t, err)
	require.Equal(t, "worker-a", resolved.Actor)
}

func TestIdentityGuideBootstrapTokenAdministration(t *testing.T) {
	guide, ok := SkillMarkdown("identity")
	require.True(t, ok)
	require.Contains(t, guide, "auth_kind=bootstrap")
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-fixture"), testenv.WithRequireTokenIdentity())
	client, err := kataclient.NewWithBearer(t.Context(), env.URL, "bootstrap-fixture")
	require.NoError(t, err)
	session := connectTestServerWithOptions(t, Options{Client: client, Scope: NewAllScope(), EnableTokenAdmin: true, Actor: "request-agent", Version: "test"})
	system := callAdministrationTool(t, session, "kata_system", map[string]any{})
	require.Equal(t, "bootstrap", system["auth_kind"])
	require.NotContains(t, system, "authenticated_actor")
	out := callAdministrationTool(t, session, "kata_token_create", map[string]any{"token_actor": "fixture-agent"})
	require.Equal(t, "fixture-agent", out["record"].(map[string]any)["actor"])
}

// The bootstrap recipe starts with the same limited catalog as mcp serve.
func TestIdentityGuideBootstrapFromStartupCatalog(t *testing.T) {
	guide, ok := SkillMarkdown("identity")
	require.True(t, ok)
	_, bootstrap, ok := strings.Cut(guide, "## MCP bootstrap token administration")
	require.True(t, ok)
	steps := regexp.MustCompile(`kata_load_system|kata_load_tokens|kata_system|kata_tokens`).FindAllString(bootstrap, -1)
	require.Equal(t, []string{"kata_load_system", "kata_load_tokens", "kata_system", "kata_tokens"}, steps)

	env := testenv.New(t, testenv.WithAuthToken("bootstrap-fixture"), testenv.WithRequireTokenIdentity())
	client, err := kataclient.NewWithBearer(t.Context(), env.URL, "bootstrap-fixture")
	require.NoError(t, err)
	session := connectRawTestServerWithOptions(t, Options{Client: client, Scope: NewAllScope(), EnableTokenAdmin: true, Actor: "request-agent", Version: "test", StartupSections: ServeStartupSections(), ServeStartup: true})
	for _, step := range steps {
		result := callAdministrationTool(t, session, step, map[string]any{})
		if step == "kata_system" {
			require.Equal(t, "bootstrap", result["auth_kind"])
			require.NotContains(t, result, "authenticated_actor")
		}
	}
}
