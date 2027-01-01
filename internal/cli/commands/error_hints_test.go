package commands

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/google/shlex"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/testenv"
)

func TestErrorHintsArchivedProjectRestoreAndInit(t *testing.T) {
	clitest.SetupKataEnv(t)
	t.Setenv("KATA_SERVER", "")
	env := testenv.New(t)
	dir := t.TempDir()
	clitest.RunGit(t, dir, "init", "--quiet")
	clitest.RunGit(t, dir, "remote", "add", "origin", "https://github.com/example/spoke-project.git")
	project, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	_, err = realdaemon.RunCmdOutput(t, env, "projects", "remove", "spoke-project")
	require.NoError(t, err)

	_, err = realdaemon.RunCmdOutput(t, env, "projects", "restore", clitest.Itoa(project.ID))
	require.NoError(t, err)
	_, err = realdaemon.RunCmdOutput(t, env, "--workspace", dir, "init")
	require.NoError(t, err)
	alias, err := env.DB.AliasByIdentity(t.Context(), "github.com/example/spoke-project")
	require.NoError(t, err)
	assert.Equal(t, project.ID, alias.ProjectID)
}

func TestErrorHintsCreateCommand(t *testing.T) {
	for _, name := range []string{"team's $project", "-flag"} {
		t.Run(name, func(t *testing.T) {
			clitest.SetupKataEnv(t)
			t.Setenv("KATA_SERVER", "")
			env := testenv.New(t)
			dir, _ := realdaemon.InitLocalBoundWorkspace(t, env, "bound-project")
			_, stderr, err := clitest.ExecuteRootCapture(t, clitest.ContextWithBaseURL(t.Context(), env.URL), "--workspace", dir, "--project", name, "list")
			require.Error(t, err)
			_, hint, ok := strings.Cut(stderr, "\nhint: run ")
			require.True(t, ok, stderr)
			command, _, ok := strings.Cut(hint, "\n")
			require.True(t, ok, stderr)
			args, err := shlex.Split(command)
			require.NoError(t, err)
			require.NotEmpty(t, args)
			require.Equal(t, "kata", args[0])
			_, err = realdaemon.RunCmdOutput(t, env, args[1:]...)
			require.NoError(t, err)
			_, err = env.DB.ProjectByName(t.Context(), name)
			require.NoError(t, err)
		})
	}
}

func TestErrorHintsUnboundWorkspace(t *testing.T) {
	clitest.SetupKataEnv(t)
	t.Setenv("KATA_SERVER", "")
	env := testenv.New(t)
	workspace := t.TempDir()
	want := strings.Replace(clitest.ProjectInitHint, "kata init", "kata --workspace "+cli.ShellQuote(workspace)+" init", 1)
	for _, mode := range []string{"human", "agent", "json"} {
		t.Run(mode, func(t *testing.T) {
			stdout, stderr, err := clitest.ExecuteRootCapture(t, clitest.ContextWithBaseURL(t.Context(), env.URL),
				"--workspace", workspace, "list", "--format", mode)
			require.Error(t, err)
			assert.Equal(t, cli.ExitNotFound, cli.ExitCodeForErr(err, cli.RunEEntered))
			assert.Empty(t, stdout)
			switch mode {
			case "human":
				assert.Contains(t, stderr, "\nhint: "+want+"\n")
			case "agent":
				assert.Contains(t, stderr, "\nHint: "+want+"\n")
				assert.True(t, strings.HasPrefix(stderr, "ERR list not_found:"))
			case "json":
				var got struct {
					Error struct {
						Hint     string `json:"hint"`
						Code     string `json:"code"`
						ExitCode int    `json:"exit_code"`
					} `json:"error"`
				}
				require.NoError(t, json.Unmarshal([]byte(stderr), &got))
				assert.Equal(t, want, got.Error.Hint)
				assert.Equal(t, "project_not_initialized", got.Error.Code)
				assert.Equal(t, cli.ExitNotFound, got.Error.ExitCode)
			}
		})
	}
}

func TestErrorHintsOutputAndOmission(t *testing.T) {
	for _, tc := range []struct{ name, field, want string }{
		{"present", `,"hint":"try again"`, "try again"},
		{"absent", "", ""},
		{"empty", `,"hint":""`, ""},
		{"null", `,"hint":null`, ""},
	} {
		for _, mode := range []cli.OutputMode{cli.OutputHuman, cli.OutputAgent, cli.OutputJSON} {
			t.Run(fmt.Sprintf("%s/%s", tc.name, mode), func(t *testing.T) {
				body := `{"error":{"code":"idempotency_mismatch","message":"conflict"` + tc.field + `}}`
				var out bytes.Buffer
				cli.EmitErrorForMode(&out, cli.APIErrFromBody(http.StatusConflict, []byte(body)), mode, true)
				text := out.String()
				assert.Contains(t, text, "conflict")
				if tc.want == "" {
					assert.NotContains(t, strings.ToLower(text), "hint")
					return
				}
				switch mode {
				case cli.OutputHuman:
					assert.Contains(t, text, "\nhint: try again\n")
				case cli.OutputAgent:
					assert.Contains(t, text, "\nHint: try again\n")
				case cli.OutputJSON:
					assert.Contains(t, text, `"hint":"try again"`)
				}
			})
		}
	}
}

func TestErrorHintsAgentKeepsFollowupOnOneLine(t *testing.T) {
	cliErr := cli.APIErrFromBody(http.StatusNotFound, []byte(`{"error":{"code":"project_not_initialized","message":"missing\nextra message","hint":"try again\nextra hint"}}`))
	var out bytes.Buffer
	cli.EmitAgentError(&out, "list", cliErr)
	assert.Equal(t, "ERR list not_found: missing\nHint: try again\n", out.String())
}

func TestErrorHintsNameCLIFlags(t *testing.T) {
	clitest.SetupKataEnv(t)
	t.Setenv("KATA_SERVER", "")
	env := testenv.New(t)
	dir, _ := realdaemon.InitLocalBoundWorkspace(t, env, "example-project")
	ctx := clitest.ContextWithBaseURL(t.Context(), env.URL)
	newIssue := func(t *testing.T) string {
		return realdaemon.RunCLI(t, env, dir, "--quiet", "create", "hint fixture "+t.Name())
	}
	closeArgs := []string{"--done", "--commit", "abc1234", "--message", "Closed the hint fixture after verifying the scenario."}
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T) []string
		hint  string
	}{
		{"projects remove", func(t *testing.T) []string {
			newIssue(t)
			return []string{"projects", "remove", "example-project"}
		}, "close or purge the open issues first, or pass --force"},
		{"projects detach", func(*testing.T) []string {
			return []string{"projects", "detach", "local://" + dir}
		}, "pass --force to drop it anyway, or attach a replacement alias first"},
		{"close already closed", func(t *testing.T) []string {
			ref := newIssue(t)
			realdaemon.RunCLI(t, env, dir, append([]string{"close", ref}, closeArgs...)...)
			return append([]string{"close", ref, "--idempotency-key", "close-retry"}, closeArgs...)
		}, "omit --idempotency-key to accept the current state"},
		{"claim if unowned", func(t *testing.T) []string {
			ref := newIssue(t)
			realdaemon.RunCLI(t, env, dir, "--as", "alice", "claim", ref)
			return []string{"--as", "bob", "claim", ref, "--if-unowned"}
		}, "choose another issue or check kata --workspace " + cli.ShellQuote(dir) + " status <ref>"},
		{"list empty meta key", func(*testing.T) []string {
			return []string{"list", "--meta", "=value"}
		}, "pass --meta key or --meta key=value"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"--workspace", dir, "--agent"}, tc.setup(t)...)
			_, stderr, err := clitest.ExecuteRootCapture(t, ctx, args...)
			require.Error(t, err)
			assert.Contains(t, stderr, "\nHint: "+tc.hint+"\n")
		})
	}
}

func TestErrorHintsDaemonCommands(t *testing.T) {
	clitest.ResetFlags(t)
	for _, suggestion := range []string{
		"run `kata projects remove id:4 --force` first",
		"run `kata projects restore id:3` or pick a different name",
		"run `kata federation leave id:2` first",
		"pause the target with kata cron pause --project id:4, or resume the source with kata cron resume --project id:5, then merge",
		"run 'kata projects restore id:3' to bring it back",
		`run "kata init"`,
		"run kata projects create -- '-name'",
		"run kata bridge unbind 'example#abc4' before deleting or purging it",
		"cannot read link; remove it with kata docbank attachments rm abc4 file",
		"use the priority field: kata edit example#abc4 --priority N or kata_edit with priority",
		"kata federation root-key repin --project id:2",
		"run kata bridge resume x, or run kata bridge unbind x",
		"under their own account: kata comment example#abc4 --confirm review",
		"use the priority field: kata create --priority N or kata_create with priority",
		"see all child links with `kata show --json -- example#abc4`",
	} {
		body, err := json.Marshal(map[string]any{"error": map[string]string{"code": "conflict", "message": suggestion, "hint": suggestion}})
		require.NoError(t, err)
		cli.Flags.Daemon = ""
		assert.Equal(t, suggestion, cli.APIErrFromBody(http.StatusConflict, body).Hint)
		cli.Flags.Daemon = "team"
		got := cli.APIErrFromBody(http.StatusConflict, body)
		want := strings.ReplaceAll(suggestion, "kata ", "kata --daemon team ")
		assert.Equal(t, want, got.Hint)
		assert.Equal(t, want, got.Message)
	}
	got := cli.APIErrFromBody(http.StatusNotFound, []byte(`{"error":{"message":"no kata project is attached to this workspace","hint":"upgrade the kata daemon"}}`))
	assert.Equal(t, "no kata project is attached to this workspace", got.Message)
	assert.Equal(t, "upgrade the kata daemon", got.Hint)

	got = cli.APIErrFromBody(http.StatusServiceUnavailable, []byte(`{"error":{"code":"docbank_hub_not_configured","hint":"run kata docbank setup on the root hub"}}`))
	assert.Equal(t, "run kata docbank setup on the root hub", got.Hint)

	for _, hint := range []string{
		"run `kata docbank setup` on the Kata server",
		"Run kata doctor on the daemon host",
	} {
		body, err := json.Marshal(map[string]any{"error": map[string]string{"hint": hint}})
		require.NoError(t, err)
		assert.Equal(t, hint, cli.APIErrFromBody(http.StatusServiceUnavailable, body).Hint)
	}
}

func TestErrorHintsQuotedScope(t *testing.T) {
	clitest.ResetFlags(t)
	cli.Flags.Daemon = "team's lab"
	cli.Flags.Workspace = t.TempDir() + "/two words"
	got := cli.APIErrFromBody(http.StatusConflict, []byte(`{"error":{"hint":"run 'kata projects restore id:3' first"}}`))
	_, rest, ok := strings.Cut(got.Hint, "`")
	require.True(t, ok, got.Hint)
	command, _, ok := strings.Cut(rest, "`")
	require.True(t, ok)
	args, err := shlex.Split(command)
	require.NoError(t, err)
	assert.Equal(t, []string{"kata", "--daemon", cli.Flags.Daemon, "--workspace", cli.Flags.Workspace, "projects", "restore", "id:3"}, args)
}
