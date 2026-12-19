package mcpserver

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
	kataclient "go.kenn.io/kata/pkg/client"
)

// Lookup-only direction appears before shared mutation guidance.
func TestLookupGuidePrecedesWriteInstructions(t *testing.T) {
	guide, ok := SkillMarkdown("issues")
	require.True(t, ok)
	scope := strings.Index(guide, "The connection fixes")
	require.GreaterOrEqual(t, scope, 0)
	preamble := strings.Join(strings.Fields(guide[:scope]), " ")
	require.Contains(t, preamble, "lookup-only requests, search and inspect, report findings and limitations")
	require.Contains(t, preamble, "stop without issue writes")
	require.Contains(t, preamble, "directions below apply to separately authorized writes")
	for _, tool := range []string{"kata_comment", "kata_set_metadata", "kata_create"} {
		require.Greater(t, strings.Index(guide, tool), scope, tool)
	}
	require.Equal(t, 1, strings.Count(guide, "The connection fixes"))
	lookup, _, ok := strings.Cut(guide[scope:], "The following examples apply only to separately authorized writes")
	require.True(t, ok)
	lookup = strings.Join(strings.Fields(lookup), " ")
	for _, instruction := range []string{
		"kata_projects is already available, list projects first",
		"do not load project mutation tools solely for lookup; try kata_search",
		"omit project, then inspect its project or projects field",
		"call kata_load_issue_discovery, then refresh the tool list",
		"Omit status to include open and closed issues",
		"Check complete, next_cursor, truncation, degradation and errors; follow available continuation",
		"If lexical pagination is unsupported, retry without mode or cursor; report bounded coverage",
		"If comments_truncated, use kata_brief with comment_limit; pass next_comment_offset as comment_offset for older windows",
		"live windows can shift",
		"kata_search_docs for \"exhaustive issue discovery\" and \"progressive tool catalog\"",
		"pass the returned MCP reference section IDs to kata_read_doc",
	} {
		assert.Contains(t, lookup, instruction)
	}
}

// Older daemons reject lexical pagination but can still return bounded matches.
func TestLookupOlderDaemonBoundedFallback(t *testing.T) {
	client := reviewClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/health":
			writeJSON(w, map[string]any{"ok": true, "api_schema_version": "0.26.0"})
		case "/api/v1/projects/42/search":
			writeJSON(w, map[string]any{"query": "export", "mode": "lexical", "results": []any{map[string]any{"issue": issueJSON(42, "spoke-project", "spk1"), "score": 1.0}}})
		default:
			http.NotFound(w, r)
		}
	})
	scope, err := NewBoundScope(ProjectIdentity{ID: 42, Name: "spoke-project"})
	require.NoError(t, err)
	session := connectRawTestServerWithOptions(t, Options{Client: client, Scope: scope, Actor: "example-agent", Version: "test", StartupSections: []string{"issue_discovery"}})
	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_search", Arguments: map[string]any{"project": "spoke-project", "query": "export", "mode": "lexical"}})
	require.NoError(t, err)
	require.True(t, result.IsError)
	require.Contains(t, string(mustJSON(t, result.Content)), "requires daemon API 0.27.0")
	result, err = session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_search", Arguments: map[string]any{"project": "spoke-project", "query": "export"}})
	require.NoError(t, err)
	require.False(t, result.IsError, "%s", mustJSON(t, result))
	require.Len(t, result.StructuredContent.(map[string]any)["results"], 1)
}

// Both cold and preloaded clients see the issues guide at the discovery entry point.
func TestLookupGuideAdvertisedByDiscoveryTools(t *testing.T) {
	for _, preloaded := range []bool{false, true} {
		t.Run(fmt.Sprint(preloaded), func(t *testing.T) {
			options := Options{Client: inertTestClient(t), ProjectID: 42, ProjectName: "spoke-project", Actor: "example-agent", Version: "test"}
			if preloaded {
				options.StartupSections = []string{"issue_discovery"}
			}
			options.LoadedSections = &LoadedSections{}
			session := connectRawTestServerWithOptions(t, options)
			check := func(names ...string) {
				t.Helper()
				listed, err := session.ListTools(t.Context(), nil)
				require.NoError(t, err)
				for _, name := range names {
					found := false
					for _, tool := range listed.Tools {
						if tool.Name == name {
							found = true
							require.Contains(t, tool.Description, `kata_skills`)
							require.Contains(t, tool.Description, `issues`)
						}
					}
					require.True(t, found, name)
				}
			}
			check("kata_load_issue_discovery")
			if !preloaded {
				result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_load_issue_discovery", Arguments: map[string]any{}})
				require.NoError(t, err)
				require.False(t, result.IsError)
				// A fresh connection observes the server's saved selection without
				// depending on client catalog notification timing.
				session = connectRawTestServerWithOptions(t, options)
			}
			check("kata_search", "kata_show")
		})
	}
}

func TestLookupReferenceCanBeReadFromBundledDocs(t *testing.T) {
	session := connectRawTestServerWithOptions(t, Options{Client: inertTestClient(t), ProjectID: 42, ProjectName: "spoke-project", Actor: "example-agent", Version: "test", StartupSections: []string{"docs"}})
	id := "reference/mcp.md#exhaustive-issue-discovery"
	result := callAdministrationTool(t, session, "kata_search_docs", map[string]any{"query": "exhaustive issue discovery"})
	found := false
	for _, match := range result["matches"].([]any) {
		if match.(map[string]any)["id"] == id {
			found = true
		}
	}
	require.True(t, found, id)
	read := callAdministrationTool(t, session, "kata_read_doc", map[string]any{"id": id})
	require.Contains(t, read["content"], "kata_search")
	require.Contains(t, read["content"], "next_cursor")
}

// A loaded project catalog permits narrowing before any project issue search.
func TestLookupCatalogAvoidsUnselectedProjectSearch(t *testing.T) {
	session, requests := connectMultiProjectServer(t, func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/api/v1/projects/1/search":
			writeJSON(w, map[string]any{"query": "export", "mode": "lexical", "complete": true, "results": []any{}})
			return true
		case "/api/v1/projects/2/search":
			http.Error(w, "unselected project unavailable", http.StatusInternalServerError)
			return true
		}
		return false
	})
	for _, call := range []struct {
		name string
		args map[string]any
	}{
		{"kata_projects", map[string]any{}},
		{"kata_search", map[string]any{"project": "spoke-project", "query": "export", "mode": "lexical"}},
	} {
		result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: call.name, Arguments: call.args})
		require.NoError(t, err)
		require.False(t, result.IsError, "%s", mustJSON(t, result))
		if call.name == "kata_projects" {
			projects := string(mustJSON(t, result.StructuredContent))
			require.Contains(t, projects, "spoke-project")
			require.Contains(t, projects, "hub-project")
		}
	}
	require.Contains(t, *requests, "/api/v1/projects/1/search")
	require.NotContains(t, *requests, "/api/v1/projects/2/search")
}

func TestLookupRequiresProjectInMultiProjectScope(t *testing.T) {
	session, requests := connectMultiProjectServer(t, nil)
	for _, ref := range []string{"hbb1", "01ARZ3NDEKTSV4RRFFQ69G5FAV"} {
		result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_show", Arguments: map[string]any{"ref": ref}})
		require.NoError(t, err)
		require.True(t, result.IsError)
		require.Contains(t, string(mustJSON(t, result.Content)), "multi-project issue reads require project#ref")
	}
	require.Empty(t, *requests)
}

func TestLookupCanDiscoverVisibleProjectScope(t *testing.T) {
	env := testenv.New(t)
	var selected db.Project
	for _, name := range []string{"spoke-project", "hub-project"} {
		project, err := env.DB.CreateProject(t.Context(), name)
		require.NoError(t, err)
		if name == "spoke-project" {
			selected = project
		}
	}
	when := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	items := []db.ImportItem{
		{ExternalID: "open", Title: "export retry open", Author: "example-agent", Status: "open", CreatedAt: when, UpdatedAt: when},
		{ExternalID: "closed", Title: "export retry closed", Author: "example-agent", Status: "closed", CreatedAt: when, UpdatedAt: when, ClosedAt: &when},
	}
	for i := range 22 {
		items[0].Comments = append(items[0].Comments, db.ImportComment{ExternalID: fmt.Sprintf("comment-%02d", i), Author: "example-agent", Body: fmt.Sprintf("finding %02d", i), CreatedAt: when.Add(time.Duration(i) * time.Second)})
	}
	imported, _, err := env.DB.ImportBatch(t.Context(), db.ImportBatchParams{ProjectID: selected.ID, Source: "fixture", Actor: "example-agent", Items: items})
	require.NoError(t, err)
	before, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	beforeIssues, err := env.DB.ListIssues(t.Context(), db.ListIssuesParams{ProjectID: selected.ID})
	require.NoError(t, err)
	client, err := kataclient.NewWithHTTPClient(env.URL, env.HTTP)
	require.NoError(t, err)
	session := connectRawTestServerWithOptions(t, Options{Client: client, Scope: NewAllScope(), Actor: "example-agent", Version: "test"})
	catalog := callAdministrationTool(t, session, "kata_skills", map[string]any{})
	require.Contains(t, string(mustJSON(t, catalog)), "Search and inspect existing work")
	discovery := searchToolSession(t, session, "kata_search", 1)
	require.Len(t, discovery.Results, 1)
	require.Equal(t, "kata_search", discovery.Results[0].Name)
	require.Contains(t, discovery.Results[0].Guides, "issues")
	briefDiscovery := searchToolSession(t, session, "kata_brief", 1)
	require.Len(t, briefDiscovery.Results, 1)
	require.Equal(t, "kata_brief", briefDiscovery.Results[0].Name)
	require.Contains(t, briefDiscovery.Results[0].Guides, "issues")
	guide, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_skills", Arguments: map[string]any{"name": "issues"}})
	require.NoError(t, err)
	require.False(t, guide.IsError)
	require.Len(t, guide.Content, 1)
	require.Contains(t, guide.Content[0].(*sdkmcp.TextContent).Text, "stop without issue writes")
	for _, name := range []string{"kata_load_issue_discovery", "kata_search"} {
		args := map[string]any{}
		if name == "kata_search" {
			args["query"] = "export retry"
		}
		result, callErr := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: name, Arguments: args})
		require.NoError(t, callErr)
		require.False(t, result.IsError, "%s", mustJSON(t, result))
		if name == "kata_search" {
			data := result.StructuredContent.(map[string]any)
			projects := string(mustJSON(t, data["projects"]))
			require.Contains(t, projects, "spoke-project")
			require.Contains(t, projects, "hub-project")
		}
	}
	// A separate connection starts with the project catalog already available;
	// the lookup itself does not load the section that includes project writes.
	session = connectRawTestServerWithOptions(t, Options{Client: client, Scope: NewAllScope(), Actor: "example-agent", Version: "test", StartupSections: []string{"projects", "issue_discovery"}})
	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_projects", Arguments: map[string]any{}})
	require.NoError(t, err)
	require.False(t, result.IsError, "%s", mustJSON(t, result))
	require.Contains(t, string(mustJSON(t, result.StructuredContent)), "spoke-project")
	require.Contains(t, string(mustJSON(t, result.StructuredContent)), "hub-project")
	ref := selected.Name + "#" + imported.Items[0].IssueShortID
	beforeShow := callAdministrationTool(t, session, "kata_show", map[string]any{"ref": ref, "comment_limit": 100})
	shown := callAdministrationTool(t, session, "kata_show", map[string]any{"ref": ref})
	require.Equal(t, true, shown["comments_truncated"])
	brief := callAdministrationTool(t, session, "kata_brief", map[string]any{"ref": ref, "comment_limit": 20})
	offset := brief["next_comment_offset"]
	require.NotNil(t, offset)
	older := callAdministrationTool(t, session, "kata_brief", map[string]any{"ref": ref, "comment_limit": 20, "comment_offset": offset})
	require.NotContains(t, older, "next_comment_offset")
	require.Contains(t, string(mustJSON(t, older["issue"])), "finding 00")
	require.Contains(t, string(mustJSON(t, brief["issue"])), "finding 21")
	result, err = session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_search", Arguments: map[string]any{"project": "spoke-project", "query": "export retry", "mode": "lexical"}})
	require.NoError(t, err)
	require.False(t, result.IsError, "%s", mustJSON(t, result))
	data := result.StructuredContent.(map[string]any)
	seen := map[string]bool{}
	for _, hit := range data["results"].([]any) {
		issue := hit.(map[string]any)["issue"].(map[string]any)
		seen[fmt.Sprint(issue["status"])] = true
		ref := fmt.Sprint(issue["qualified_ref"])
		require.True(t, strings.HasPrefix(ref, "spoke-project#"))
		shown, callErr := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_show", Arguments: map[string]any{"ref": ref}})
		require.NoError(t, callErr)
		require.False(t, shown.IsError, "%s", mustJSON(t, shown))
	}
	require.Equal(t, map[string]bool{"open": true, "closed": true}, seen)
	after, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	require.Equal(t, before, after)
	afterIssues, err := env.DB.ListIssues(t.Context(), db.ListIssuesParams{ProjectID: selected.ID})
	require.NoError(t, err)
	require.Equal(t, beforeIssues, afterIssues)
	require.Equal(t, beforeShow, callAdministrationTool(t, session, "kata_show", map[string]any{"ref": ref, "comment_limit": 100}))
}
