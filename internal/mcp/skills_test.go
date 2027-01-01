package mcpserver

import (
	"encoding/json"
	"flag"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/storageadmin"
)

func mutatedNameGen(names []string) *rapid.Generator[string] {
	return rapid.Custom(func(t *rapid.T) string {
		name := rapid.SampledFrom(names).Draw(t, "guide")
		return rapid.SampledFrom([]string{
			strings.ToUpper(name), " " + name + "\t", "\u00a0" + name + "\u2003",
			name[:1] + " " + name[1:], "../" + name, "/" + name, name + ".md", "x" + name, name + "x",
		}).Draw(t, "mutation")
	})
}

func TestSkillsLookupOutcomes(t *testing.T) {
	// Rapid configures case counts per process; keep this test's existing budget.
	previousChecks := flag.Lookup("rapid.checks").Value.String()
	require.NoError(t, flag.Set("rapid.checks", "1000"))
	defer func() { require.NoError(t, flag.Set("rapid.checks", previousChecks)) }()
	names := []string{"setup", "quickstart", "workflow", "issues", "claiming", "closing", "teammates", "scheduling", "events", "cron", "sandbox"}
	gen := rapid.OneOf(rapid.String(), rapid.SampledFrom(names), mutatedNameGen(names), rapid.SampledFrom([]string{"", "\t\n\u2003", "/tmp/guide.md", "..", "workflow\x00"}))
	rapid.Check(t, func(rt *rapid.T) {
		raw := gen.Draw(rt, "name")
		res, out, err := (toolHandlers{}).skills(t.Context(), nil, SkillsInput{Name: raw})
		name := strings.TrimSpace(raw)
		if name != "" && !slices.Contains(names, name) {
			require.EqualError(rt, err, fmt.Sprintf("unknown guide %q; available: %s", name, strings.Join(names, ", ")))
			require.Nil(rt, res)
			require.Empty(rt, out.Skills)
			return
		}
		require.NoError(rt, err)
		require.Len(rt, res.Content, 1)
		text := res.Content[0].(*sdkmcp.TextContent).Text
		if name == "" {
			var got []string
			for _, summary := range out.Skills {
				got = append(got, summary.Name)
				require.Contains(rt, text, "- "+summary.Name+": "+summary.Title+". "+summary.Summary)
			}
			require.Equal(rt, names, got)
		} else {
			require.Len(rt, out.Skills, 1)
			require.Equal(rt, name, out.Skills[0].Name)
			md, _ := SkillMarkdown(name)
			require.Equal(rt, md, text)
		}
	})
}

func TestSkillsSchemaBoundary(t *testing.T) {
	session := connectRawTestServerWithOptions(t, Options{Client: inertTestClient(t), ProjectID: 42, ProjectName: "spoke-project", Actor: "example-agent", Version: "test-version"})
	for _, tc := range []struct {
		name string
		args map[string]any
		want string
	}{
		{"64 ASCII runes", map[string]any{"name": strings.Repeat("a", 64)}, "unknown guide"},
		{"65 ASCII runes", map[string]any{"name": strings.Repeat("a", 65)}, `validating "arguments"`},
		{"padded valid name", map[string]any{"name": "  workflow \t"}, ""},
		{"absent", map[string]any{}, ""},
		{"whitespace", map[string]any{"name": "\u2003\t"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_skills", Arguments: tc.args})
			require.NoError(t, err)
			require.Equal(t, tc.want != "", result.IsError, "%s", mustJSON(t, result))
			if tc.want != "" {
				require.Contains(t, result.Content[0].(*sdkmcp.TextContent).Text, tc.want)
			}
		})
	}
}

func TestSkillsGetReturnsOneTextBlock(t *testing.T) {
	session := connectTestServer(t)
	for _, name := range SkillGuides() {
		result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_skills", Arguments: map[string]any{"name": name}})
		require.NoError(t, err)
		require.False(t, result.IsError)
		require.Len(t, result.Content, 1)
		md, _ := SkillMarkdown(name)
		require.Equal(t, md, result.Content[0].(*sdkmcp.TextContent).Text)
		var out map[string]any
		require.NoError(t, json.Unmarshal(mustJSON(t, result.StructuredContent), &out))
		if name == "setup" {
			require.Len(t, out, 2)
			require.NotEmpty(t, out["managed_block"])
		} else {
			require.Len(t, out, 1)
		}
		entries := out["skills"].([]any)
		require.Len(t, entries, 1)
		entry := entries[0].(map[string]any)
		require.Len(t, entry, 3)
		require.Equal(t, name, entry["name"])
		require.NotEmpty(t, entry["title"])
		require.NotEmpty(t, entry["summary"])
	}
}

func TestSkillsDeterministicAndScopeIndependent(t *testing.T) {
	admin, err := storageadmin.New(storageadmin.Config{Root: t.TempDir(), SourceDSN: "source.db"})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, admin.Close()) })
	allowlist, err := NewAllowlistScope([]ProjectIdentity{{ID: 1, Name: "spoke-project", UID: "01ARZ3NDEKTSV4RRFFQ69G5FAV"}, {ID: 2, Name: "other-project", UID: "01ARZ3NDEKTSV4RRFFQ69G5FAW"}})
	require.NoError(t, err)
	bound, err := NewBoundScope(ProjectIdentity{ID: 1, Name: "spoke-project"})
	require.NoError(t, err)
	for scopeIndex, scope := range []*Scope{bound, allowlist, NewAllScope()} {
		for _, tokenAdmin := range []bool{false, true} {
			for _, teammate := range []string{"", "teammate-1"} {
				for _, storageAdmin := range []bool{false, true} {
					t.Run(fmt.Sprintf("%d/%t/%s/%t", scopeIndex, tokenAdmin, teammate, storageAdmin), func(t *testing.T) {
						options := Options{Client: inertTestClient(t), Actor: "example-agent", Version: "test-version"}
						options.Scope = scope
						options.EnableTokenAdmin = tokenAdmin
						options.Teammate = teammate
						if storageAdmin {
							options.StorageAdmin = admin
						}
						session := connectRawTestServerWithOptions(t, options)
						defer func() { require.NoError(t, session.Close()) }()
						names := append([]string{""}, SkillGuides()...)
						for _, name := range names {
							want, output, err := (toolHandlers{}).skills(t.Context(), nil, SkillsInput{Name: name})
							require.NoError(t, err)
							got, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_skills", Arguments: map[string]any{"name": name}})
							require.NoError(t, err)
							require.False(t, got.IsError)
							require.Equal(t, want.Content, got.Content)
							require.JSONEq(t, string(mustJSON(t, output)), string(mustJSON(t, got.StructuredContent)))
						}
					})
				}
			}
		}
	}
}

func TestSkillMarkdownRejectsInvalidNames(t *testing.T) {
	for _, name := range []string{"missing", "Workflow", "workflow.md", "../workflow"} {
		md, ok := SkillMarkdown(name)
		require.False(t, ok)
		require.Empty(t, md)
	}
}

func TestSkillGuidesStayBounded(t *testing.T) {
	for _, name := range SkillGuides() {
		md, ok := SkillMarkdown(name)
		require.True(t, ok)
		require.LessOrEqual(t, len(md), 16384, name)
	}
}

func TestSkillCatalogOrder(t *testing.T) {
	want := []string{"setup", "quickstart", "workflow", "issues", "claiming", "closing", "teammates", "scheduling", "events", "cron", "sandbox"}
	require.Equal(t, want, SkillGuides())
	returned := SkillGuides()
	returned[0] = "changed"
	require.Equal(t, want, SkillGuides(), "callers must not mutate the catalog")
}

// The MCP cron guide serves the embedded authoring page without its
// frontmatter, then maps its CLI steps to tools that exist in the catalog.
func TestCronSkillServesTheEmbeddedGuide(t *testing.T) {
	md, ok := SkillMarkdown("cron")
	require.True(t, ok)
	sections, err := docSections()
	require.NoError(t, err)
	var pageSections int
	for _, section := range sections {
		if strings.HasPrefix(section.id, "guide/cron-authoring.md") {
			pageSections++
			require.Contains(t, md, section.content, section.id)
		}
	}
	require.Greater(t, pageSections, 1)
	require.True(t, strings.HasPrefix(md, "# Author cron jobs with an agent\n"), "frontmatter must not reach agents")

	catalog, err := newToolSearchCatalog(discoveryOptions(t))
	require.NoError(t, err)
	for _, tool := range regexp.MustCompile("`(kata_[a-z_]+)`").FindAllStringSubmatch(md, -1) {
		_, known := catalog.tools[internalToolName(tool[1])]
		require.True(t, known || tool[1] == "kata_skills", "guide names unknown tool %s", tool[1])
	}
	for _, tool := range []string{"kata.cron_new_uid", "kata.cron_job_create", "kata.cron_job_update", "kata.cron_runs"} {
		require.Contains(t, toolSearchGuides(tool), "cron", tool)
	}
	// An agent reaching cron through the loader or create tool is sent to the guide.
	const pointer = `kata_skills {"name":"cron"}`
	require.Contains(t, catalog.tools["kata.cron_job_create"].Summary, pointer)
	for _, section := range toolSections(false, false) {
		if section.loader == "kata.load_cron" {
			require.Contains(t, section.description, pointer)
		}
	}
}

// The published weekly recipe must attach a first issue so completing it
// materializes the next occurrence, not just save a recurrence record.
func TestSchedulingGuideWeeklySeries(t *testing.T) {
	f := newCronFixture(t)
	md, ok := SkillMarkdown("scheduling")
	require.True(t, ok)
	blocks := regexp.MustCompile("(?s)```json\\n(.*?)\\n```").FindAllStringSubmatch(md, -1)
	var args map[string]any
	for _, block := range blocks {
		var example struct {
			Tool      string         `json:"tool"`
			Arguments map[string]any `json:"arguments"`
		}
		require.NoError(t, json.Unmarshal([]byte(block[1]), &example))
		if example.Tool == "kata_recurrence_update" && example.Arguments["initial_issue_ref"] != nil {
			args = example.Arguments
			break
		}
	}
	require.NotNil(t, args, "weekly example must attach its first issue")
	template, ok := args["template"].(map[string]any)
	require.True(t, ok)
	title, ok := template["title"].(string)
	require.True(t, ok)
	start, ok := args["dtstart"].(string)
	require.True(t, ok)
	date, err := time.Parse("2006-01-02", start)
	require.NoError(t, err)
	zone, ok := args["timezone"].(string)
	require.True(t, ok)
	created := callWorkflowTool(t, f.session, "kata_create", map[string]any{
		"title": "Existing review", "body": "Earlier instructions", "idempotency_key": "weekly-review-fixture",
	})
	ref := created["issue"].(map[string]any)["qualified_ref"].(string)
	callWorkflowTool(t, f.session, "kata_set_metadata", map[string]any{
		"ref": ref, "patch": map[string]any{"scheduled_on": "2026-02-01", "timezone": "America/Vancouver"},
	})
	args["initial_issue_ref"] = ref
	callAdministrationTool(t, f.session, "kata_recurrence_update", args)
	issues, err := f.store.ListIssues(t.Context(), db.ListIssuesParams{ProjectID: f.project.ID})
	require.NoError(t, err)
	require.Len(t, issues, 1)
	var initialMetadata map[string]any
	require.NoError(t, json.Unmarshal([]byte(issues[0].Metadata), &initialMetadata))
	require.Equal(t, start, initialMetadata["scheduled_on"])
	require.Equal(t, zone, initialMetadata["timezone"])
	callWorkflowTool(t, f.session, "kata_close", map[string]any{
		"ref": ref, "reason": "done", "message": "Completed the weekly review and recorded the outcome.",
		"evidence": []any{map[string]any{"type": "test", "command": "fixture review"}},
	})
	issues, err = f.store.ListIssues(t.Context(), db.ListIssuesParams{ProjectID: f.project.ID})
	require.NoError(t, err)
	require.Len(t, issues, 2)
	var successor *db.Issue
	for i := range issues {
		if issues[i].Status == "open" {
			successor = &issues[i]
		}
	}
	require.NotNil(t, successor)
	require.NotNil(t, successor.RecurrenceID)
	require.NotNil(t, successor.OccurrenceKey)
	require.Equal(t, date.AddDate(0, 0, 7).Format("2006-01-02"), *successor.OccurrenceKey)
	require.Equal(t, title, successor.Title)
	var successorMetadata map[string]any
	require.NoError(t, json.Unmarshal([]byte(successor.Metadata), &successorMetadata))
	require.Equal(t, *successor.OccurrenceKey, successorMetadata["scheduled_on"])
	require.Equal(t, zone, successorMetadata["timezone"])
}

func TestSchedulingGuideUnparksSelectedWeeklyIssue(t *testing.T) {
	f := newCronFixture(t)
	md, ok := SkillMarkdown("scheduling")
	require.True(t, ok)
	section := strings.SplitN(md, "For a completion-driven weekly series", 2)
	require.Len(t, section, 2)
	section = strings.SplitN(section[1], "The following alternative", 2)
	blocks := regexp.MustCompile("(?s)```json\\n(.*?)\\n```").FindAllStringSubmatch(section[0], -1)
	var clear, recurrence map[string]any
	for _, block := range blocks {
		var example struct {
			Tool      string         `json:"tool"`
			Arguments map[string]any `json:"arguments"`
		}
		require.NoError(t, json.Unmarshal([]byte(block[1]), &example))
		if example.Tool == "kata_set_metadata" {
			patch, ok := example.Arguments["patch"].(map[string]any)
			if ok {
				if v, exists := patch["someday"]; exists && v == nil {
					clear = example.Arguments
				}
			}
		}
		if example.Tool == "kata_recurrence_update" {
			recurrence = example.Arguments
		}
	}
	require.NotNil(t, clear, "guide must show how to remove someday when scheduling replaces parking")
	require.NotNil(t, recurrence)
	create := func(title, key string) string {
		out := callWorkflowTool(t, f.session, "kata_create", map[string]any{"title": title, "idempotency_key": key})
		return out["issue"].(map[string]any)["qualified_ref"].(string)
	}
	selected := create("Selected review", "selected")
	other := create("Unrelated ready", "unrelated")
	parked := create("Intentionally parked", "parked")
	for _, ref := range []string{selected, parked} {
		callWorkflowTool(t, f.session, "kata_set_metadata", map[string]any{"ref": ref, "patch": map[string]any{"someday": true}})
	}
	clear["ref"] = selected
	callWorkflowTool(t, f.session, "kata_set_metadata", clear)
	recurrence["initial_issue_ref"] = selected
	recurrence["dtstart"] = "2020-01-06"
	callAdministrationTool(t, f.session, "kata_recurrence_update", recurrence)
	readyRefs := func() []string {
		out := callWorkflowTool(t, f.session, "kata_ready", map[string]any{})
		var refs []string
		for _, item := range out["issues"].([]any) {
			refs = append(refs, item.(map[string]any)["qualified_ref"].(string))
		}
		return refs
	}
	require.ElementsMatch(t, []string{selected, other}, readyRefs())
	callWorkflowTool(t, f.session, "kata_close", map[string]any{
		"ref": selected, "reason": "done", "message": "Completed the weekly review and recorded the outcome.",
		"evidence": []any{map[string]any{"type": "test", "command": "fixture review"}},
	})
	ready := readyRefs()
	require.Len(t, ready, 2)
	require.Contains(t, ready, other)
	require.NotContains(t, ready, selected)
	require.NotContains(t, ready, parked)
}
