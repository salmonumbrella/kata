package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"go.kenn.io/kit/agenthook"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/jsonutil"
	"gopkg.in/yaml.v3"
)

const agentContractMarker = "--source " + legacyAgentContractHookSource

type agentHookEntry struct {
	Event            string
	GroupIndex       int
	HandlerIndex     int
	Matcher          string
	Command          string
	AlternateCommand string
	Fields           map[string]any
	GroupFields      map[string]any
	ManagedBy        string
	ForeignKind      agentHookKind
	ForeignVariants  []agentHookVariant
	MixedForeign     bool
	Kind             agentHookKind
	Contract         bool
	Attention        bool
}

type agentHookVariant struct {
	Field         string
	Command       string
	ParsedCommand string
	Kind          agentHookKind
}

// Expand only for reporting and conflict selection, never for mutation.
func foreignAgentHookEntries(entries []agentHookEntry) []agentHookEntry {
	var foreign []agentHookEntry
	for _, entry := range entries {
		if entry.MixedForeign {
			for _, variant := range entry.ForeignVariants {
				variantEntry := entry
				variantEntry.ForeignKind = variant.Kind
				variantEntry.ForeignVariants = []agentHookVariant{variant}
				foreign = append(foreign, variantEntry)
			}
		} else if entry.ForeignKind != "" {
			foreign = append(foreign, entry)
		}
	}
	return foreign
}

// Keep handler type and argument semantics while isolating one platform's
// command. A command with a Windows override is the POSIX variant.
func classifyAgentHookVariantForGOOS(agent agenthook.Agent, handler map[string]any, field, command, goos string) agentHookKind {
	variant := maps.Clone(handler)
	for _, name := range agentHookCommandFields {
		delete(variant, name)
	}
	variant[field] = command
	if field == "command" {
		if windows, ok := handler["commandWindows"].(string); ok && windows != "" {
			goos = "linux"
		}
	}
	return classifyAgentHookHandlerForGOOS(agent, variant, goos)
}

func classifyAgentHookCommentCandidateForGOOS(agent agenthook.Agent, handler map[string]any, field, command, goos string) agentHookKind {
	kind := classifyAgentHookHandlerForGOOS(agent, map[string]any{field: command}, goos)
	if kind == "" && (agent == agenthook.AgentCodex || agent == agenthook.AgentCopilot) {
		kind = classifyAgentHookVariantForGOOS(agent, handler, field, command, goos)
	}
	return kind
}

// Kit validates native structure before these shared ownership and no-op reads.
func inspectAgentHookEntries(agent agenthook.Agent, path string) ([]agentHookEntry, error) {
	data, err := os.ReadFile(path) //nolint:gosec // G304: path is the selected agent config.
	if errors.Is(err, os.ErrNotExist) {
		return []agentHookEntry{}, nil
	}
	if err != nil {
		return nil, err
	}
	if err := validateAgentHookSnapshot(agent, path, data); err != nil {
		return nil, err
	}
	return parseAgentHookEntries(agent, data)
}

func parseAgentHookEntries(agent agenthook.Agent, data []byte) ([]agentHookEntry, error) {
	var document map[string]any
	if len(bytes.TrimSpace(data)) == 0 {
		return []agentHookEntry{}, nil
	}
	if agent == agenthook.AgentHermes {
		if err := yaml.Unmarshal(data, &document); err != nil {
			return nil, err
		}
	} else {
		if err := json.Unmarshal(data, &document, jsonutil.PreserveNumberLiterals()); err != nil {
			return nil, err
		}
	}
	hooks, _ := document["hooks"].(map[string]any)
	events := make([]string, 0, len(hooks))
	for event := range hooks {
		events = append(events, event)
	}
	sort.Strings(events)
	entries := []agentHookEntry{}
	for _, event := range events {
		groups, _ := hooks[event].([]any)
		for index, raw := range groups {
			group, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			if agent != agenthook.AgentCursor && agent != agenthook.AgentCopilot && agent != agenthook.AgentHermes {
				handlers, _ := group["hooks"].([]any)
				for handlerIndex, rawHandler := range handlers {
					handler, ok := rawHandler.(map[string]any)
					if ok {
						entries = append(entries, makeAgentHookEntry(agent, event, index, handlerIndex, group, handler))
					}
				}
			} else {
				entries = append(entries, makeAgentHookEntry(agent, event, -1, index, nil, group))
			}
		}
	}
	if err := markForeignAgentHookEntries(agent, entries); err != nil {
		return nil, err
	}
	return entries, nil
}

func makeAgentHookEntry(agent agenthook.Agent, event string, groupIndex, handlerIndex int, group, handler map[string]any) agentHookEntry {
	matcher := handler["matcher"]
	if group != nil {
		matcher = group["matcher"]
	}

	entry := agentHookEntry{Event: event, GroupIndex: groupIndex, HandlerIndex: handlerIndex, Fields: map[string]any{}, GroupFields: map[string]any{}}
	for key, value := range group {
		if key != "hooks" {
			entry.GroupFields[key] = value
		}
	}
	// Every handler field participates: fields such as args and if change
	// execution semantics even when the command and timeout are unchanged.
	maps.Copy(entry.Fields, handler)
	if matcher != nil {
		entry.Fields["matcher"] = matcher
	}
	entry.Matcher, _ = matcher.(string)
	entry.Command, _ = handler["command"].(string)
	if entry.Command == "" {
		entry.Command, _ = handler["bash"].(string)
	}
	// Report an exec-form handler as the command line it runs.
	if executable, args, execForm, _ := agentHookExecForm(agent, handler); execForm {
		if commands, err := agenthook.BuildCommand(executable, args...); err == nil {
			entry.Command = commands.Native
		}
	}
	entry.AlternateCommand, _ = handler["commandWindows"].(string)
	if entry.AlternateCommand == "" {
		entry.AlternateCommand, _ = handler["powershell"].(string)
	}
	entry.setKind(classifyAgentHookHandler(agent, handler))
	return entry
}

func (entry *agentHookEntry) setKind(kind agentHookKind) {
	entry.Kind = kind
	entry.Contract = kind == contractHook
	entry.Attention = kind == attentionStartHook || kind == attentionEndHook
}

func claimForeignAgentHooks(entries []agentHookEntry) {
	for i := range entries {
		if entries[i].ForeignKind != "" && !entries[i].MixedForeign {
			entries[i].setKind(entries[i].ForeignKind)
		}
	}
}

// Kit interprets manager metadata; classification still requires an exact Kata command.
func markForeignAgentHookEntries(agent agenthook.Agent, entries []agentHookEntry) error {
	return markForeignAgentHookEntriesForGOOS(agent, entries, runtime.GOOS)
}

func markForeignAgentHookEntriesForGOOS(agent agenthook.Agent, entries []agentHookEntry, goos string) error {
	for i := range entries {
		e := &entries[i]
		manager, err := agenthook.ManagedBy(agent, e.Fields, e.GroupFields)
		if err != nil {
			return err
		}
		if manager == "" {
			continue
		}
		kind := e.Kind
		var cleaned map[string]any
		if kind == "" {
			fields := maps.Clone(e.Fields)
			for _, field := range agentHookCommandFields {
				command, ok := fields[field].(string)
				if !ok {
					continue
				}
				// Only remove a comment Kit recognizes on this command. Try each
				// hash so quoted hashes in paths and comment text stay intact.
				owner, err := agenthook.ManagedBy(agent, map[string]any{field: command}, nil)
				if err != nil {
					return err
				}
				if owner == "" {
					continue
				}
				for pos := 0; pos < len(command); pos++ {
					if command[pos] != '#' {
						continue
					}
					candidate := maps.Clone(fields)
					candidate[field] = strings.TrimSpace(command[:pos])
					candidateCommand := strings.TrimSpace(command[:pos])
					classify := classifyAgentHookCommentCandidateForGOOS(agent, fields, field, candidateCommand, goos)
					if classify != "" {
						fields = candidate
						break
					}
				}
			}
			kind = classifyAgentHookHandlerForGOOS(agent, fields, goos)
			cleaned = fields
		}
		if kind == "" && (agent == agenthook.AgentCodex || agent == agenthook.AgentCopilot) {
			if raw, exists := e.Fields["type"]; exists && raw != "command" {
				continue
			}
			if _, _, execForm, ok := agentHookExecForm(agent, e.Fields); !ok || execForm {
				continue
			}
			fields := []string{"command", "commandWindows"}
			if agent == agenthook.AgentCopilot {
				fields = []string{"bash", "powershell"}
			}
			for _, field := range fields {
				command, ok := cleaned[field].(string)
				if !ok || command == "" {
					continue
				}
				variantKind := classifyAgentHookVariantForGOOS(agent, cleaned, field, command, goos)
				if variantKind != "" {
					original, _ := e.Fields[field].(string)
					e.ForeignVariants = append(e.ForeignVariants, agentHookVariant{Field: field, Command: original, ParsedCommand: command, Kind: variantKind})
				}
			}
			if uniform := uniformAgentHookVariantKind(cleaned, e.ForeignVariants); uniform != "" {
				kind = uniform
				e.ForeignVariants = nil
			} else if len(e.ForeignVariants) > 0 {
				e.ManagedBy = manager
				e.MixedForeign = true
				e.ForeignKind = e.ForeignVariants[0].Kind
			}
		}
		if kind != "" {
			e.ManagedBy = manager
			e.ForeignKind = kind
			e.setKind("")
		}
	}
	return nil
}

// A handler is safe to take over only if every populated command field is a
// recognized variant of the same kind. Unknown fields must remain protected.
func uniformAgentHookVariantKind(fields map[string]any, variants []agentHookVariant) agentHookKind {
	if len(variants) == 0 {
		return ""
	}
	kind := variants[0].Kind
	for _, field := range agentHookCommandFields {
		raw, exists := fields[field]
		if !exists {
			continue
		}
		value, ok := raw.(string)
		if !ok {
			return ""
		}
		if value == "" {
			continue
		}
		found := false
		for _, variant := range variants {
			if variant.Field == field && variant.Kind == kind {
				found = true
				break
			}
		}
		if !found {
			return ""
		}
	}
	return kind
}

func ownedContractMatches(current, planned []agentHookEntry) bool {
	return ownedAgentHookEntriesMatch(current, planned, contractHook)
}

func agentHookContractEvent(agent agenthook.Agent) string {
	switch agent {
	case agenthook.AgentHermes:
		return "pre_llm_call"
	case agenthook.AgentCursor:
		return "sessionStart"
	default:
		return string(agenthook.EventSessionStart)
	}
}

func hasAgentHookContract(agent agenthook.Agent, entries []agentHookEntry) bool {
	for _, entry := range entries {
		if effectiveAgentHookDefault(agent, entry) && entry.Event == agentHookContractEvent(agent) && kitAgentHookMatcherCoversLifecycle(agent, entry) {
			return true
		}
	}
	return false
}

func mixedAgentHookContractPresentForGOOS(agent agenthook.Agent, entry agentHookEntry, goos string) bool {
	if !mixedAgentHookContractMayRunForGOOS(agent, entry, goos) {
		return false
	}
	eligible := entry
	eligible.setKind(contractHook)
	if !effectiveAgentHookDefault(agent, eligible) || !kitAgentHookMatcherCoversLifecycle(agent, eligible) {
		return false
	}
	return true
}

// A partial matcher, condition, or short timeout can still run on some events.
func mixedAgentHookContractMayRunForGOOS(agent agenthook.Agent, entry agentHookEntry, goos string) bool {
	if !entry.MixedForeign || !strings.EqualFold(entry.Event, agentHookContractEvent(agent)) {
		return false
	}
	selected := agentHookPlatformField(agent, entry, goos)
	for _, variant := range entry.ForeignVariants {
		if variant.Field == selected && variant.Kind == contractHook {
			return true
		}
	}
	return false
}

func agentHookWorkspacePath() (string, error) {
	if flags.Workspace != "" {
		return filepath.Abs(flags.Workspace)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	return discoverAgentHookWorkspace(cwd)
}

func discoverAgentHookWorkspace(path string) (string, error) {
	discovered, err := config.DiscoverPaths(path)
	if err != nil {
		return "", err
	}
	return config.WriteDestination(discovered, path), nil
}

func sameAgentHookFile(a, b string) bool {
	aAbs, aErr := filepath.Abs(a)
	bAbs, bErr := filepath.Abs(b)
	if aErr == nil && bErr == nil && aAbs == bAbs {
		return true
	}
	aInfo, aErr := os.Stat(a)
	bInfo, bErr := os.Stat(b)
	return aErr == nil && bErr == nil && os.SameFile(aInfo, bInfo)
}

func agentHookDuplicateHint(ctx context.Context, agent agenthook.Agent, userPath, workspace string) (string, error) {
	if agent != agenthook.AgentCodex {
		return "", nil
	}
	workspacePath := filepath.Join(workspace, ".codex", "hooks.json")
	if sameAgentHookFile(userPath, workspacePath) {
		return "", nil
	}
	entries, err := inspectAgentHookEntries(agent, workspacePath)
	if err != nil {
		return "", fmt.Errorf("inspect workspace hooks: %w", err)
	}
	if hasAgentHookContract(agent, entries) {
		tracked, err := codexHookFileTracked(ctx, workspace)
		if err != nil {
			return "", err
		}
		if tracked {
			return "workspace duplicate is in tracked .codex/hooks.json; kata init --with-codex-hooks keeps shared hooks for teammates", nil
		}
		return "run kata init --with-codex-hooks here to drop the workspace duplicate", nil
	}
	return "", nil
}
