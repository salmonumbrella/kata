package main

import (
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kit/agenthook"
)

func TestMixedForeignPlatformHooks(t *testing.T) {
	for _, tc := range []struct{ agent, config string }{
		{"codex", `{"hooks":{"SessionStart":[{"_managedBy":"fixture-manager:hook","hooks":[{"type":"command","command":"kata agent-hook contract codex","commandWindows":"other-program"}]}]}}`},
		{"codex", `{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"other-program","commandWindows":"kata agent-hook contract codex # fixture-manager:hook"}]}]}}`},
		{"copilot", `{"hooks":{"SessionStart":[{"type":"command","bash":"kata agent-hook contract copilot # fixture-manager:hook","powershell":"other-program"}]}}`},
		{"copilot", `{"hooks":{"SessionStart":[{"type":"command","bash":"other-program","powershell":"kata agent-hook contract copilot # fixture-manager:hook"}]}}`},
	} {
		t.Run(tc.agent+tc.config, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "hooks.json")
			root, err := os.OpenRoot(dir)
			require.NoError(t, err)
			t.Cleanup(func() { _ = root.Close() })
			require.NoError(t, os.WriteFile(path, []byte(tc.config), 0600))
			entries, err := parseAgentHookEntries(agenthook.Agent(tc.agent), []byte(tc.config))
			require.NoError(t, err)
			require.Len(t, foreignAgentHookEntries(entries), 1)
			require.Equal(t, contractHook, foreignAgentHookEntries(entries)[0].ForeignKind)
			opts := nativeAgentHookOptions{Agent: tc.agent, ConfigPath: path, Executable: "kata", Contract: true}
			plan, err := planKitAgentHooks(opts, false)
			require.NoError(t, err)
			require.Len(t, plan.Foreign, 1)
			require.False(t, nativeAgentHookPlanChanged(plan))
			opts.Replace = true
			for _, remove := range []bool{false, true} {
				_, err = planKitAgentHooks(opts, remove)
				require.ErrorContains(t, err, "other platform")
			}
			got, err := root.ReadFile("hooks.json")
			require.NoError(t, err)
			require.Equal(t, tc.config, string(got))
		})
	}
}

func TestMixedForeignCLIStatusAndUninstall(t *testing.T) {
	isolateAgentHookHomes(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "hooks.json")
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = root.Close() })
	original := `{"hooks":{"SessionStart":[{"matcher":"*","_managedBy":"fixture-manager:hook","hooks":[{"type":"command","command":"kata agent-hook contract codex","commandWindows":"other-program","custom":"keep"}]}]}}`
	require.NoError(t, os.WriteFile(path, []byte(original), 0600))
	for _, args := range [][]string{
		{"agent-hook", "install", "codex", "--config", path, "--dry-run"},
		{"agent-hook", "install", "codex", "--config", path},
		{"agent-hook", "uninstall", "codex", "--config", path},
		{"agent-hook", "status", "codex", "--config", path, "--json"},
		{"agent-hook", "status", "codex", "--config", path},
	} {
		resetFlags(t)
		out, _, err := executeAgentHook(t, strings.NewReader(""), args...)
		require.NoError(t, err)
		require.Contains(t, out, "fixture-manager")
		if args[1] != "status" {
			require.Contains(t, out, "other platform")
		}
		data, err := root.ReadFile("hooks.json")
		require.NoError(t, err)
		require.Equal(t, original, string(data))
	}
	for _, action := range []string{"install", "uninstall"} {
		resetFlags(t)
		_, _, err := executeAgentHook(t, strings.NewReader(""), "agent-hook", action, "codex", "--config", path, "--replace", "--dry-run")
		require.ErrorContains(t, err, "other platform")
	}
}

func TestMixedForeignKindsAndLegacyControls(t *testing.T) {
	const mixed = `{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"kata agent-hook contract codex # fixture-manager:x","commandWindows":"kata agent-hook attention-native codex start # fixture-manager:x"}]}]}}`
	entries, err := parseAgentHookEntries(agenthook.AgentCodex, []byte(mixed))
	require.NoError(t, err)
	foreign := foreignAgentHookEntries(entries)
	require.Len(t, foreign, 2)
	require.Equal(t, contractHook, foreign[0].ForeignKind)
	require.Equal(t, attentionStartHook, foreign[1].ForeignKind)
	require.False(t, selectedForeignAgentHook(nativeAgentHookOptions{Attention: true}, foreign[0].ForeignKind))
	require.True(t, selectedForeignAgentHook(nativeAgentHookOptions{Attention: true}, foreign[1].ForeignKind))
	for _, data := range []string{
		`{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"kata agent-hook contract codex","commandWindows":"other-program"}]}]}}`,
		`{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"echo kata agent-hook contract codex","commandWindows":"other-program","_managedBy":"fixture-manager:x"}]}]}}`,
		`{"hooks":{"SessionStart":[{"hooks":[{"type":"prompt","command":"kata agent-hook contract codex # fixture-manager:x","commandWindows":"other-program"}]}]}}`,
		`{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"kata agent-hook contract codex # fixture-manager:x","args":["unexpected"],"commandWindows":"other-program"}]}]}}`,
		`{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"kata agent-hook contract codex # fixture-manager:x","args":"unexpected","commandWindows":"other-program"}]}]}}`,
	} {
		entries, err := parseAgentHookEntries(agenthook.AgentCodex, []byte(data))
		require.NoError(t, err)
		require.Empty(t, foreignAgentHookEntries(entries))
	}
}

func TestMixedForeignQuotedHashAndSameKind(t *testing.T) {
	data := `{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"\"/tmp/kata#fixture/kata\" agent-hook contract codex # fixture-manager:x","commandWindows":"other-program"}]}]}}`
	entries, err := parseAgentHookEntries(agenthook.AgentCodex, []byte(data))
	require.NoError(t, err)
	require.Len(t, foreignAgentHookEntries(entries), 1)
	require.Equal(t, contractHook, entries[0].ForeignKind)
	data = `{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"kata agent-hook contract codex","commandWindows":"kata agent-hook contract codex","_managedBy":"fixture-manager:x"}]}]}}`
	entries, err = parseAgentHookEntries(agenthook.AgentCodex, []byte(data))
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.False(t, entries[0].MixedForeign)
	claimForeignAgentHooks(entries)
	require.Equal(t, contractHook, entries[0].Kind)
}

func TestMixedForeignWindowsSameKindTakeover(t *testing.T) {
	handler := map[string]any{
		"type": "command", "_managedBy": "fixture-manager:x",
		"command":        `'/tmp/example path/kata' agent-hook contract codex`,
		"commandWindows": `"C:\Program Files\kata\kata.exe" agent-hook contract codex`,
	}
	entry := makeAgentHookEntry(agenthook.AgentCodex, "SessionStart", 0, 0, map[string]any{}, handler)
	entry.setKind(classifyAgentHookHandlerForGOOS(agenthook.AgentCodex, handler, "windows"))
	require.Empty(t, entry.Kind)
	entries := []agentHookEntry{entry}
	require.NoError(t, markForeignAgentHookEntriesForGOOS(agenthook.AgentCodex, entries, "windows"))
	require.False(t, entries[0].MixedForeign)
	require.Equal(t, contractHook, entries[0].ForeignKind)
	claimForeignAgentHooks(entries)
	require.Equal(t, contractHook, entries[0].Kind)
	path := filepath.Join(t.TempDir(), "hooks.json")
	writeAgentHookConfig(t, path, map[string]any{"hooks": map[string]any{"SessionStart": []any{map[string]any{"hooks": []any{handler}}}}})
	plan, err := planKitAgentHooks(nativeAgentHookOptions{Agent: "codex", ConfigPath: path, Executable: os.Args[0], Contract: true, Replace: true}, false)
	require.NoError(t, err)
	require.True(t, nativeAgentHookPlanChanged(plan))

	// An additional unrecognized command field prevents whole-handler claim.
	handler["bash"] = "other-program"
	entry = makeAgentHookEntry(agenthook.AgentCodex, "SessionStart", 0, 0, map[string]any{}, handler)
	entry.setKind(classifyAgentHookHandlerForGOOS(agenthook.AgentCodex, handler, "windows"))
	entries = []agentHookEntry{entry}
	require.NoError(t, markForeignAgentHookEntriesForGOOS(agenthook.AgentCodex, entries, "windows"))
	require.True(t, entries[0].MixedForeign)
	claimForeignAgentHooks(entries)
	require.Empty(t, entries[0].Kind)
}

func TestMixedForeignUserContractKeepsPortableInitHook(t *testing.T) {
	home := isolateAgentHookHomes(t)
	path := filepath.Join(home, "codex", "hooks.json")
	workspace := t.TempDir()
	workspacePath := filepath.Join(workspace, ".codex", "hooks.json")
	command, windows := "kata agent-hook contract codex", "other-program"
	if runtime.GOOS == "windows" {
		command, windows = "other-program", "kata agent-hook contract codex"
	}
	for _, tc := range []struct {
		name    string
		group   map[string]any
		handler map[string]any
		present bool
	}{
		{"default", nil, nil, true},
		{"matcher", map[string]any{"matcher": "resume"}, nil, true},
		{"timeout", nil, map[string]any{"timeout": 1}, true},
		{"condition", nil, map[string]any{"if": "fixture-condition"}, true},
		{"group condition", map[string]any{"if": "fixture-condition"}, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler := map[string]any{"type": "command", "command": command, "commandWindows": windows, "_managedBy": "fixture-manager:x"}
			maps.Copy(handler, tc.handler)
			group := map[string]any{"hooks": []any{handler}}
			maps.Copy(group, tc.group)
			writeAgentHookConfig(t, path, map[string]any{"hooks": map[string]any{"SessionStart": []any{group}}})
			found, err := codexUserContractPath(workspacePath)
			require.NoError(t, err)
			require.Empty(t, found)
			found, err = codexMixedUserContractPath(workspacePath)
			require.NoError(t, err)
			if tc.present {
				require.Equal(t, path, found)
			} else {
				require.Empty(t, found)
			}
			opts := nativeAgentHookOptions{Agent: "codex", ConfigPath: workspacePath, Dir: workspace, Executable: "kata", Contract: true, Attention: true}
			plan, err := planInitCodexHooks(t.Context(), opts)
			require.NoError(t, err)
			require.True(t, plan.Contract)
			require.Contains(t, strings.Join(plan.Warnings, " "), "duplicate injection")
		})
	}
	writeAgentHookConfig(t, path, map[string]any{"hooks": map[string]any{"SessionStart": []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": command, "commandWindows": windows, "_managedBy": "fixture-manager:x"}}}}}})
	writeAgentHookConfig(t, workspacePath, map[string]any{"hooks": map[string]any{"SessionStart": []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": "kata agent-hook contract codex", "commandWindows": "kata agent-hook contract codex"}}}}}})
	root, err := os.OpenRoot(filepath.Dir(path))
	require.NoError(t, err)
	t.Cleanup(func() { _ = root.Close() })
	before, err := root.ReadFile("hooks.json")
	require.NoError(t, err)
	opts := nativeAgentHookOptions{Agent: "codex", ConfigPath: workspacePath, Dir: workspace, Executable: "kata", Contract: true, Attention: true}
	plan, err := planInitCodexHooks(t.Context(), opts)
	require.NoError(t, err)
	require.True(t, plan.Contract)
	require.Contains(t, string(plan.Changes[0].Content), "agent-hook contract codex")
	require.Contains(t, strings.Join(plan.Warnings, " "), "duplicate injection")
	require.Contains(t, strings.Join(plan.Warnings, " "), path)
	after, err := root.ReadFile("hooks.json")
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestMixedForeignInitPreservesWorkspaceConfig(t *testing.T) {
	isolateAgentHookHomes(t)
	dir := t.TempDir()
	path := filepath.Join(dir, ".codex", "hooks.json")
	writeAgentHookConfig(t, path, map[string]any{"hooks": map[string]any{"SessionStart": []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": "kata agent-hook contract codex", "commandWindows": "other-program", "_managedBy": "fixture-manager:x"}}}}}})
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = root.Close() })
	before, err := root.ReadFile(".codex/hooks.json")
	require.NoError(t, err)
	changed, _, err := applyCodexHooks(t.Context(), dir)
	require.False(t, changed)
	require.ErrorContains(t, err, "other platform")
	require.ErrorContains(t, err, "fixture-manager")
	after, err := root.ReadFile(".codex/hooks.json")
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestMixedForeignInitWarningWhenWorkspaceInstallBlocked(t *testing.T) {
	home := isolateAgentHookHomes(t)
	userPath := filepath.Join(home, "codex", "hooks.json")
	workspace := t.TempDir()
	workspacePath := filepath.Join(workspace, ".codex", "hooks.json")
	command, windows := "kata agent-hook contract codex", "other-program"
	if runtime.GOOS == "windows" {
		command, windows = "other-program", "kata agent-hook contract codex"
	}
	writeAgentHookConfig(t, userPath, map[string]any{"hooks": map[string]any{"SessionStart": []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": command, "commandWindows": windows, "_managedBy": "user-manager:x"}}}}}})
	writeAgentHookConfig(t, workspacePath, map[string]any{"hooks": map[string]any{"SessionStart": []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": "kata agent-hook attention-native codex start", "_managedBy": "workspace-manager:x"}}}}}})
	opts := nativeAgentHookOptions{Agent: "codex", ConfigPath: workspacePath, Dir: workspace, Executable: "kata", Contract: true, Attention: true}
	plan, err := planInitCodexHooks(t.Context(), opts)
	require.NoError(t, err)
	require.NotEmpty(t, plan.Foreign)
	require.False(t, plan.Contract)
	warning := strings.Join(plan.Warnings, " ")
	require.Contains(t, warning, "may run a contract")
	require.Contains(t, warning, "workspace contract can cause duplicate injection")
	require.NotContains(t, warning, "kept portable workspace contract")
}

func TestMixedForeignUninstallPreservesVariantAndRemovesOwned(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hooks.json")
	data := `{"hooks":{"SessionStart":[{"matcher":"*","hooks":[{"type":"command","command":"kata agent-hook attention-native codex start","commandWindows":"other-program","_managedBy":"fixture-manager:x","custom":"keep"},{"type":"command","command":"kata agent-hook contract codex"}]}]}}`
	require.NoError(t, os.WriteFile(path, []byte(data), 0600))
	opts := nativeAgentHookOptions{Agent: "codex", ConfigPath: path, Executable: "kata", Contract: true, Attention: true}
	plan, err := planKitAgentHooks(opts, true)
	require.NoError(t, err)
	require.Len(t, plan.Foreign, 1)
	require.True(t, nativeAgentHookPlanChanged(plan))
	require.Contains(t, string(plan.Changes[0].Content), "other-program")
	require.Contains(t, string(plan.Changes[0].Content), "fixture-manager:x")
	require.Contains(t, string(plan.Changes[0].Content), "custom")
	entries, err := parseAgentHookEntries(agenthook.AgentCodex, plan.Changes[0].Content)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.True(t, entries[0].MixedForeign)
}

func TestMixedForeignExcludedContractDoesNotBlockAttention(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hooks.json")
	data := `{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"kata agent-hook contract codex","commandWindows":"other-program","_managedBy":"fixture-manager:x"}]}]}}`
	require.NoError(t, os.WriteFile(path, []byte(data), 0600))
	opts := nativeAgentHookOptions{Agent: "codex", ConfigPath: path, Executable: "kata", Attention: true, RemoveContract: true, Replace: true}
	plan, err := planKitAgentHooks(opts, false)
	require.NoError(t, err)
	require.Empty(t, plan.Foreign)
	require.Contains(t, string(plan.Changes[0].Content), "other-program")
	require.Contains(t, string(plan.Changes[0].Content), "fixture-manager:x")
}

func TestMixedForeignHealthyDuplicateIsPerKind(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hooks.json")
	opts := nativeAgentHookOptions{Agent: "codex", ConfigPath: path, Executable: os.Args[0], Contract: true}
	plan, err := planKitAgentHooks(opts, false)
	require.NoError(t, err)
	_, err = publishNativeAgentHookPlan(plan)
	require.NoError(t, err)
	doc := readAgentHookConfig(t, path)
	hooks := doc["hooks"].(map[string]any)
	groups := hooks["SessionStart"].([]any)
	groups = append(groups, map[string]any{"hooks": []any{map[string]any{"type": "command", "command": "kata agent-hook contract codex", "commandWindows": "kata agent-hook attention-native codex start", "_managedBy": "fixture-manager:x"}}})
	hooks["SessionStart"] = groups
	writeAgentHookConfig(t, path, doc)
	entries, err := inspectAgentHookEntries(agenthook.AgentCodex, path)
	require.NoError(t, err)
	healthy, err := healthyAgentSetupDuplicates(opts, entries, nil)
	require.NoError(t, err)
	require.True(t, healthy[contractHook])
	require.False(t, healthy[attentionStartHook])
}

func TestMixedForeignOfflineSetupAndDoctor(t *testing.T) {
	isolateAgentHookHomes(t)
	path, err := agenthook.ConfigPath(agenthook.AgentCopilot)
	require.NoError(t, err)
	writeAgentHookConfig(t, path, map[string]any{"hooks": map[string]any{"SessionStart": []any{map[string]any{"type": "command", "bash": "kata agent-hook contract copilot # fixture-manager:x", "powershell": "other-program"}}}})
	capability, err := lookupAgentHookCapability("copilot")
	require.NoError(t, err)
	status, _, err := inspectOfflineAgentSetupWithPrefs(t.Context(), capability, t.TempDir(), config.AgentHooksConfig{})
	require.NoError(t, err)
	require.Equal(t, "foreign", string(status.State))
	require.Contains(t, status.Reason, "fixture-manager")
	require.Contains(t, status.NextStep, "other platform")
	check := doctorCheckFromSetupStatus("Copilot", status)
	require.Contains(t, check.Summary, "fixture-manager")
	require.Contains(t, check.Fix, "other platform")
}

func TestMixedForeignStatusPlatformSelection(t *testing.T) {
	bin := t.TempDir()
	executable := filepath.Join(bin, executableName("kata"))
	if runtime.GOOS == "windows" {
		require.NoError(t, os.WriteFile(executable, nil, 0600))
	} else {
		testExecutable, err := os.Executable()
		require.NoError(t, err)
		require.NoError(t, os.Symlink(testExecutable, executable))
	}
	t.Setenv("PATH", bin)
	path := filepath.Join(t.TempDir(), "hooks.json")
	data := `{"hooks":{"SessionStart":[{"hooks":[{"type":"command","_managedBy":"fixture-manager:x","command":"kata agent-hook contract codex","commandWindows":"kata agent-hook attention-native codex start"}]}]}}`
	require.NoError(t, os.WriteFile(path, []byte(data), 0600))
	for _, tc := range []struct{ goos, field string }{{"linux", "command"}, {"windows", "commandWindows"}} {
		status, err := readAgentHookStatusForGOOS(agenthook.AgentCodex, path, t.TempDir(), tc.goos)
		require.NoError(t, err)
		require.Len(t, status.Entries, 2)
		require.Equal(t, tc.goos == "linux", status.Present)
		for _, entry := range status.Entries {
			require.NotNil(t, entry.Effective)
			require.Equal(t, entry.Field == tc.field, *entry.Effective)
			require.Equal(t, "fixture-manager", entry.ManagedBy)
			require.Equal(t, "kata", entry.Executable)
			if runtime.GOOS != "windows" {
				require.True(t, entry.ExecutableExists)
			}
		}
	}
}

func TestMixedForeignStatusDefaultCoverage(t *testing.T) {
	for _, tc := range []struct {
		name, groupExtra, handlerExtra string
		present                        bool
	}{
		{"unconditional", "", "", true},
		{"restricted matcher", `"matcher":"resume",`, "", false},
		{"short timeout", "", `,"timeout":1`, false},
		{"conditional handler", "", `,"if":"fixture-condition"`, false},
		{"conditional group", `"if":"fixture-condition",`, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "hooks.json")
			data := `{"hooks":{"SessionStart":[{` + tc.groupExtra + `"hooks":[{"type":"command","command":"kata agent-hook contract codex","commandWindows":"other-program","_managedBy":"fixture-manager:x"` + tc.handlerExtra + `}]}]}}`
			require.NoError(t, os.WriteFile(path, []byte(data), 0600))
			status, err := readAgentHookStatusForGOOS(agenthook.AgentCodex, path, t.TempDir(), "linux")
			require.NoError(t, err)
			require.Equal(t, tc.present, status.Present)
			require.Len(t, status.Entries, 1)
			require.True(t, *status.Entries[0].Effective)
			require.Equal(t, "fixture-manager", status.Entries[0].ManagedBy)
		})
	}
}

func TestMixedForeignVariantClassificationBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		handler              map[string]any
		field, command, goos string
		want                 agentHookKind
	}{
		{"non-command", map[string]any{"type": "prompt", "commandWindows": "other"}, "command", "kata agent-hook contract codex", "linux", ""},
		{"nonempty args", map[string]any{"type": "command", "args": []any{"unexpected"}, "commandWindows": "other"}, "command", "kata agent-hook contract codex", "linux", ""},
		{"malformed args", map[string]any{"type": "command", "args": "unexpected", "commandWindows": "other"}, "command", "kata agent-hook contract codex", "linux", ""},
		{"posix field on windows host", map[string]any{"type": "command", "commandWindows": "other"}, "command", `'/tmp/kata path/kata' agent-hook contract codex`, "windows", contractHook},
		{"windows native without override", map[string]any{"type": "command"}, "command", `"C:\Program Files\kata\kata.exe" agent-hook contract codex`, "windows", contractHook},
		{"windows override", map[string]any{"type": "command", "command": "other"}, "commandWindows", `"C:\Program Files\kata\kata.exe" agent-hook contract codex`, "linux", contractHook},
		{"shell wrapper", map[string]any{"type": "command", "commandWindows": "other"}, "command", "echo kata agent-hook contract codex", "linux", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, classifyAgentHookVariantForGOOS(agenthook.AgentCodex, tc.handler, tc.field, tc.command, tc.goos))
		})
	}
}

func TestMixedForeignCommentCandidatesKeepWindowsSyntax(t *testing.T) {
	for _, agent := range []agenthook.Agent{agenthook.AgentClaude, agenthook.AgentCodex} {
		command := `"C:\Program Files\kata\kata.exe" agent-hook contract ` + string(agent)
		handler := map[string]any{"type": "command", "command": command}
		require.Equal(t, contractHook, classifyAgentHookCommentCandidateForGOOS(agent, handler, "command", command, "windows"))
	}
}

func TestMixedForeignCodexSetupAndDoctor(t *testing.T) {
	home := isolateAgentHookHomes(t)
	installCodexAgentFixture(t, "normal")
	t.Setenv("TEST_HOOK_TRUST", "trusted")
	path := filepath.Join(home, "codex", "hooks.json")
	writeAgentHookConfig(t, path, map[string]any{"hooks": map[string]any{"SessionStart": []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": "kata agent-hook contract codex", "commandWindows": "other-program", "_managedBy": "fixture-manager:x"}}}}}})
	root, err := os.OpenRoot(filepath.Join(home, "codex"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = root.Close() })
	before, err := root.ReadFile("hooks.json")
	require.NoError(t, err)
	for _, args := range [][]string{{"--check", "codex"}, {"codex"}} {
		resetFlags(t)
		report, err := runAgentSetup(t, args...)
		require.Error(t, err)
		require.Contains(t, report.Rows[0].Reason, "fixture-manager")
		require.Contains(t, report.Rows[0].NextStep, "other platform")
		got, err := root.ReadFile("hooks.json")
		require.NoError(t, err)
		require.Equal(t, before, got)
	}
	check := doctorAgent(t.Context(), "codex")
	require.Contains(t, check.Summary, "fixture-manager")
	require.Contains(t, check.Fix, "other platform")
}
