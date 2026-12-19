package main

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/testfix"
)

func TestProjectsShowWorkspaceReadOnly(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	p, err := env.DB.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	dir := testfix.InitGitRepo(t)
	testfix.RunGit(t, dir, "remote", "add", "origin", "git@example.org:group/repo.git")
	testfix.WriteKataToml(t, dir, p.Name)
	subdir := filepath.Join(dir, "src")
	require.NoError(t, os.Mkdir(subdir, 0700))
	args := []string{"projects", "show", "--workspace", subdir, "--json"}
	show := func(role, authority string) {
		t.Helper()
		out := requireCmdOutput(t, env, args...)
		var response struct {
			Project struct {
				UID        string
				Name       string
				Federation struct {
					Role      string
					Authority string `json:"root_authority_uid"`
				}
			}
		}
		require.NoError(t, json.Unmarshal([]byte(out), &response))
		assert.Equal(t, p.UID, response.Project.UID)
		assert.Equal(t, p.Name, response.Project.Name)
		assert.Equal(t, role, response.Project.Federation.Role)
		assert.Equal(t, authority, response.Project.Federation.Authority)
	}
	show("standalone", "")
	_, err = env.DB.AttachAlias(ctx, p.ID, "example.org/group/repo", "git")
	require.NoError(t, err)
	testfix.WriteKataToml(t, dir, "old-name")
	file := filepath.Join(dir, ".kata.toml")
	before, err := fs.ReadFile(os.DirFS(dir), ".kata.toml")
	require.NoError(t, err)
	show("standalone", "")
	after, err := fs.ReadFile(os.DirFS(dir), ".kata.toml")
	require.NoError(t, err)
	assert.Equal(t, before, after)
	require.NoError(t, os.Remove(file))
	show("standalone", "")
}

func TestProjectsShowWorkspaceUnbound(t *testing.T) {
	env := testenv.New(t)
	_, err := runCmdOutput(t, env, "projects", "show", "--workspace", t.TempDir(), "--json")
	assert.Equal(t, "project_not_initialized", requireCLIError(t, err, ExitNotFound).Code)
}

func TestProjectsShowWorkspaceRecordedAuthority(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("test-owner"), testenv.WithRequireTokenIdentity())
	ctx := t.Context()
	p, err := env.DB.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	dir := t.TempDir()
	testfix.WriteKataToml(t, dir, p.Name)
	_, err = env.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: p.ID, Role: db.FederationRoleSpoke, HubURL: "https://daemon.example", HubProjectID: 7, HubProjectUID: p.UID,
		Actor: "member", Enabled: true, PushEnabled: true, ReplayHorizonEventID: 1,
	})
	require.NoError(t, err)
	args := []string{"projects", "show", "--workspace", dir, "--json"}
	checkState := func(want string) {
		t.Helper()
		var result struct {
			Project struct {
				Federation struct {
					ConnectionState string `json:"connection_state"`
				}
			}
		}
		require.NoError(t, json.Unmarshal([]byte(requireCmdOutput(t, env, args...)), &result))
		assert.Equal(t, want, result.Project.Federation.ConnectionState)
	}
	checkState("unknown")
	binding, err := env.DB.FederationBindingByProject(ctx, p.ID)
	require.NoError(t, err)
	binding.Enabled = false
	_, err = env.DB.UpsertFederationBinding(ctx, binding)
	require.NoError(t, err)
	checkState("paused")
	binding.Enabled = true
	_, err = env.DB.UpsertFederationBinding(ctx, binding)
	require.NoError(t, err)
	require.NoError(t, env.DB.RecordFederationSyncError(ctx, p.ID, errors.New("offline"), time.Now()))
	checkState("offline")
	out := requireCmdOutput(t, env, args...)
	var native struct {
		Project struct {
			Federation struct {
				Role      string
				Authority string `json:"root_authority_uid"`
			}
		}
	}
	require.NoError(t, json.Unmarshal([]byte(out), &native))
	assert.Equal(t, "leaf", native.Project.Federation.Role)
	assert.Empty(t, native.Project.Federation.Authority)
	const root = "00000000000000000000000001"
	const upstream = "00000000000000000000000002"
	public, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	require.NoError(t, env.DB.PinRootAuthority(ctx, db.RootKeyPin{ProjectUID: p.UID, AuthorityUID: root, KeyID: db.RootPublicKeyID(public), PublicKey: public}))
	_, err = env.DB.SetRelayBindingConfig(ctx, p.ID, db.RelayBindingConfig{
		ProtocolVersion: db.RelayProtocolVersion, BindingUID: "00000000000000000000000003",
		UpstreamInstanceUID: upstream, AuthorityUID: root, HubPath: []string{root, upstream, env.DB.InstanceUID()}, LocalActor: "member", ResetEpoch: 1,
	})
	require.NoError(t, err)
	out = requireCmdOutput(t, env, args...)
	var response struct {
		Project struct {
			UID        string
			Federation struct {
				Authority string `json:"root_authority_uid"`
			}
		}
	}
	require.NoError(t, json.Unmarshal([]byte(out), &response))
	assert.Equal(t, p.UID, response.Project.UID)
	assert.Equal(t, root, response.Project.Federation.Authority)
	for _, role := range []string{"standalone", "root"} {
		sibling, err := env.DB.CreateProject(ctx, role+"-project")
		require.NoError(t, err)
		siblingDir := t.TempDir()
		testfix.WriteKataToml(t, siblingDir, sibling.Name)
		if role == "root" {
			_, err = env.DB.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: sibling.ID, Role: db.FederationRoleHub, HubProjectUID: sibling.UID, Enabled: true})
			require.NoError(t, err)
		}
		var got struct {
			Project struct {
				UID        string
				Federation struct {
					Role      string
					Authority string `json:"root_authority_uid"`
				}
			}
		}
		require.NoError(t, json.Unmarshal([]byte(requireCmdOutput(t, env, "projects", "show", "--workspace", siblingDir, "--json")), &got))
		assert.Equal(t, sibling.UID, got.Project.UID)
		assert.Equal(t, role, got.Project.Federation.Role)
		expectedRoot := ""
		if role == "root" {
			expectedRoot = env.DB.InstanceUID()
		}
		assert.Equal(t, expectedRoot, got.Project.Federation.Authority)
	}
	team, _, err := env.DB.CreateTeam(ctx, "project-team", "owner")
	require.NoError(t, err)
	_, err = env.DB.SetTeamMembership(ctx, team.UID, "member", true, "owner")
	require.NoError(t, err)
	_, _, err = env.DB.SetProjectAccessPolicy(ctx, db.ProjectAccessPolicy{ProjectUID: p.UID, Visibility: "teams", TeamUIDs: []string{team.UID}}, "owner")
	require.NoError(t, err)
	_, _, err = env.DB.CreateAPIToken(ctx, db.CreateAPITokenParams{PlaintextToken: "member-token", Actor: "member", AdminActor: db.BootstrapActor})
	require.NoError(t, err)
	t.Setenv("KATA_AUTH_TOKEN", "member-token")
	for _, mode := range []string{"--json", "text", "--agent"} {
		t.Run(mode, func(t *testing.T) {
			args := []string{"projects", "show", "--workspace", dir}
			if mode != "text" {
				args = append(args, mode)
			}
			out := requireCmdOutput(t, env, args...)
			assert.Contains(t, out, p.UID)
			assert.NotContains(t, out, root)
			if mode == "--json" {
				var result map[string]any
				require.NoError(t, json.Unmarshal([]byte(out), &result))
				project := result["project"].(map[string]any)
				federation := project["federation"].(map[string]any)
				assert.NotContains(t, federation, "root_authority_uid")
			} else {
				assert.Contains(t, out, "root_authority_uid=unknown")
			}
		})
	}
}

func TestProjectsShowWorkspaceTextAndNameFallback(t *testing.T) {
	env := testenv.New(t)
	p, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	dir := testfix.InitGitRepo(t)
	testfix.RunGit(t, dir, "remote", "add", "origin", "not-a-valid-remote")
	testfix.WriteKataToml(t, dir, p.Name)
	for _, mode := range []string{"human", "--agent"} {
		t.Run(mode, func(t *testing.T) {
			args := []string{"projects", "show", "--workspace", dir}
			if mode == "--agent" {
				args = append(args, mode)
			}
			out := requireCmdOutput(t, env, args...)
			assert.Contains(t, out, p.UID)
			assert.Contains(t, out, "standalone")
			assert.Contains(t, out, "unknown")
		})
	}
}

func TestProjectsResolveSource(t *testing.T) {
	env := testenv.New(t)
	p, err := env.DB.CreateProject(t.Context(), "resolve-fixture")
	require.NoError(t, err)
	dir := testfix.InitGitRepo(t)
	testfix.RunGit(t, dir, "remote", "add", "origin", "git@example.org:group/fixture.git")
	testfix.WriteKataToml(t, dir, p.Name)
	check := func(source string, attached bool) {
		t.Helper()
		out := requireCmdOutput(t, env, "projects", "resolve", dir, "--json")
		var got struct {
			Source          string `json:"source"`
			AliasAttached   bool   `json:"alias_attached"`
			KataTomlPresent bool   `json:"kata_toml_present"`
		}
		require.NoError(t, json.Unmarshal([]byte(out), &got))
		assert.Equal(t, source, got.Source)
		assert.Equal(t, attached, got.AliasAttached)
		assert.True(t, got.KataTomlPresent)
	}
	check("name", false)
	_, err = env.DB.AttachAlias(t.Context(), p.ID, "example.org/group/fixture", "git")
	require.NoError(t, err)
	check("git", true)
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = root.Close() })
	before, err := root.ReadFile(".kata.toml")
	require.NoError(t, err)
	check("git", true)
	after, err := root.ReadFile(".kata.toml")
	require.NoError(t, err)
	assert.Equal(t, before, after)
	require.NoError(t, os.Remove(filepath.Join(dir, ".kata.toml")))
	out := requireCmdOutput(t, env, "projects", "resolve", dir, "--json")
	var got struct {
		KataTomlPresent bool `json:"kata_toml_present"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	assert.False(t, got.KataTomlPresent)
	_, err = runCmdOutput(t, env, "projects", "resolve", t.TempDir(), "--json")
	assert.Equal(t, "project_not_initialized", requireCLIError(t, err, ExitNotFound).Code)
}

func TestProjectsResolveLocalAliasSource(t *testing.T) {
	env := testenv.New(t)
	p, err := env.DB.CreateProject(t.Context(), "local-fixture")
	require.NoError(t, err)
	dir := testfix.InitGitRepo(t)
	testfix.WriteKataToml(t, dir, p.Name)
	disc, err := config.DiscoverPaths(dir)
	require.NoError(t, err)
	alias, err := config.ComputeAliasIdentity(t.Context(), disc)
	require.NoError(t, err)
	_, err = env.DB.AttachAlias(t.Context(), p.ID, alias.Identity, alias.Kind)
	require.NoError(t, err)
	out := requireCmdOutput(t, env, "projects", "resolve", dir, "--json")
	var result struct {
		Source        string `json:"source"`
		AliasAttached bool   `json:"alias_attached"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &result))
	assert.Equal(t, "local", result.Source)
	assert.True(t, result.AliasAttached)
}

func TestProjectsResolveBrokenAliasFallsBackToName(t *testing.T) {
	env := testenv.New(t)
	p, err := env.DB.CreateProject(t.Context(), "broken-alias")
	require.NoError(t, err)
	dir := testfix.InitGitRepo(t)
	testfix.RunGit(t, dir, "remote", "add", "origin", "not-a-valid-remote")
	testfix.WriteKataToml(t, dir, p.Name)
	out := requireCmdOutput(t, env, "projects", "resolve", dir, "--json")
	var result map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &result))
	assert.Contains(t, result, "alias_attached")
	assert.Nil(t, result["alias_attached"])
	assert.Contains(t, out, p.UID)
}

func TestProjectsResolveDoesNotStartDaemon(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_SERVER", "")
	_, err := runCmdOutput(t, nil, "projects", "resolve", t.TempDir(), "--json")
	ce := requireCLIError(t, err, ExitDaemonUnavail)
	assert.Contains(t, ce.Message, "no daemon running")
	entries, err := os.ReadDir(home)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestProjectsResolvePrefersAliasOnNameConflict(t *testing.T) {
	env := testenv.New(t)
	first, err := env.DB.CreateProject(t.Context(), "alias-fixture")
	require.NoError(t, err)
	second, err := env.DB.CreateProject(t.Context(), "name-fixture")
	require.NoError(t, err)
	dir := testfix.InitGitRepo(t)
	testfix.RunGit(t, dir, "remote", "add", "origin", "git@example.org:group/conflict.git")
	testfix.WriteKataToml(t, dir, second.Name)
	_, err = env.DB.AttachAlias(t.Context(), first.ID, "example.org/group/conflict", "git")
	require.NoError(t, err)
	out := requireCmdOutput(t, env, "projects", "resolve", dir, "--json")
	assert.Contains(t, out, first.UID)
	_, err = runCmdOutput(t, env, "projects", "show", "--workspace", dir, "--json")
	require.Error(t, err)
}

func TestProjectsResolveDoesNotRepairRuntime(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_SERVER", "")
	runtimeDir, err := config.RuntimeDir()
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(runtimeDir, 0700))
	require.NoError(t, os.Chmod(runtimeDir, 0755)) //nolint:gosec // G302: deliberately insecure temporary runtime tests read-only discovery.
	before, err := os.Stat(runtimeDir)
	require.NoError(t, err)
	if before.Mode().Perm() != 0755 {
		t.Skip("filesystem does not retain directory permissions")
	}
	_, _ = runCmdOutput(t, nil, "projects", "resolve", t.TempDir(), "--json")
	after, err := os.Stat(runtimeDir)
	require.NoError(t, err)
	assert.Equal(t, before.Mode().Perm(), after.Mode().Perm())
	entries, err := os.ReadDir(runtimeDir)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestProjectsResolveAgentOutput(t *testing.T) {
	env := testenv.New(t)
	project, err := env.DB.CreateProject(t.Context(), "agent-fixture")
	require.NoError(t, err)
	dir := t.TempDir()
	testfix.WriteKataToml(t, dir, project.Name)
	out := requireCmdOutput(t, env, "projects", "resolve", dir, "--agent")
	assert.Equal(t, "OK projects count=1\n- project=agent-fixture uid="+project.UID+" source=name\n", out)
}
