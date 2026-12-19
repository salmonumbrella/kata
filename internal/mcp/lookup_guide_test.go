package mcpserver

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
	kataclient "go.kenn.io/kata/pkg/client"
)

// Lookup-only direction appears before shared mutation guidance.
func TestLookupGuidePrecedesWriteInstructions(t *testing.T) {
	guide, ok := SkillMarkdown("issues")
	require.True(t, ok)
	stop := strings.Index(guide, "For lookup-only requests")
	require.GreaterOrEqual(t, stop, 0)
	for _, tool := range []string{"kata_comment", "kata_set_metadata", "kata_create"} {
		require.Greater(t, strings.Index(guide, tool), stop, tool)
	}
	require.Equal(t, 1, strings.Count(guide, "The connection fixes"))
	require.Greater(t, strings.Index(guide, "The connection fixes"), stop)
	require.Contains(t, guide, "kata_load_issue_discovery")
	require.Contains(t, guide, "next_cursor")
	require.Contains(t, guide, "comments_truncated")
	require.Contains(t, guide, "project or projects")
	require.Contains(t, guide, "kata_projects")
	require.Contains(t, guide, "do not load project mutation tools")
	require.Contains(t, guide, "kata_search_docs")
	require.Contains(t, guide, "kata_read_doc")
}

// Both cold and preloaded clients see the issues guide at the discovery entry point.
func TestLookupGuideAdvertisedByDiscoveryTools(t *testing.T) {
	for _, preloaded := range []bool{false, true} {
		t.Run(fmt.Sprint(preloaded), func(t *testing.T) {
			options := Options{Client: inertTestClient(t), ProjectID: 42, ProjectName: "spoke-project", Actor: "example-agent", Version: "test"}
			if preloaded {
				options.StartupSections = []string{"issue_discovery"}
			}
			changed := make(chan struct{}, 1)
			session := connectRawTestServerWithClientOptions(t, options, &sdkmcp.ClientOptions{ToolListChangedHandler: func(context.Context, *sdkmcp.ToolListChangedRequest) {
				select {
				case changed <- struct{}{}:
				default:
				}
			}})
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
				select {
				case <-changed:
				case <-time.After(time.Second):
					t.Fatal("MCP catalog change notification did not arrive")
				}
			}
			check("kata_search", "kata_show")
		})
	}
}

func TestLookupReferenceCanBeReadFromBundledDocs(t *testing.T) {
	session := connectRawTestServerWithOptions(t, Options{Client: inertTestClient(t), ProjectID: 42, ProjectName: "spoke-project", Actor: "example-agent", Version: "test", StartupSections: []string{"docs"}})
	for query, id := range map[string]string{
		"exhaustive issue discovery": "reference/mcp.md#exhaustive-issue-discovery",
		"progressive tool catalog":   "reference/mcp.md#progressive-tool-catalog",
	} {
		result := callAdministrationTool(t, session, "kata_search_docs", map[string]any{"query": query})
		matches := result["matches"].([]any)
		found := false
		for _, match := range matches {
			if match.(map[string]any)["id"] == id {
				found = true
			}
		}
		require.True(t, found, id)
		read := callAdministrationTool(t, session, "kata_read_doc", map[string]any{"id": id})
		require.NotEmpty(t, read["content"])
	}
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
	}
	require.Empty(t, *requests)
}

// Following the read recipe through the native loader leaves no issue events.
func TestLookupReadPathDoesNotMutate(t *testing.T) {
	env := testenv.New(t)
	project, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	when := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	items := []db.ImportItem{
		{ExternalID: "open", Title: "export retry open", Author: "example-agent", Status: "open", CreatedAt: when, UpdatedAt: when},
	}
	imported, _, err := env.DB.ImportBatch(t.Context(), db.ImportBatchParams{ProjectID: project.ID, Source: "fixture", Actor: "example-agent", Items: items})
	require.NoError(t, err)
	before, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	beforeIssues, err := env.DB.ListIssues(t.Context(), db.ListIssuesParams{ProjectID: project.ID})
	require.NoError(t, err)
	client, err := kataclient.NewWithHTTPClient(env.URL, env.HTTP)
	require.NoError(t, err)
	scope, err := NewBoundScope(ProjectIdentity{ID: project.ID, UID: project.UID, Name: project.Name})
	require.NoError(t, err)
	session := connectRawTestServerWithOptions(t, Options{Client: client, Scope: scope, Actor: "example-agent", Version: "test"})
	call := func(name string, args map[string]any) map[string]any {
		t.Helper()
		result, callErr := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: name, Arguments: args})
		require.NoError(t, callErr)
		require.False(t, result.IsError, "%s", mustJSON(t, result))
		data, _ := result.StructuredContent.(map[string]any)
		return data
	}
	catalog := call("kata_skills", map[string]any{})
	require.Contains(t, string(mustJSON(t, catalog)), "Search and inspect existing work")
	discovery := searchToolSession(t, session, "find issues about a bug", 3)
	require.NotEmpty(t, discovery.Results)
	require.Equal(t, "kata_search", discovery.Results[0].Name)
	require.Contains(t, discovery.Results[0].Guides, "issues")
	briefDiscovery := searchToolSession(t, session, "kata_brief", 1)
	require.Len(t, briefDiscovery.Results, 1)
	require.Equal(t, "kata_brief", briefDiscovery.Results[0].Name)
	require.Contains(t, briefDiscovery.Results[0].Guides, "issues")
	call("kata_skills", map[string]any{"name": "issues"})
	call("kata_load_issue_discovery", map[string]any{})
	tools, err := session.ListTools(t.Context(), nil)
	require.NoError(t, err)
	require.Contains(t, toolNames(tools.Tools), "kata_search")
	ref := project.Name + "#" + imported.Items[0].IssueShortID
	beforeShow := call("kata_show", map[string]any{"ref": ref, "comment_limit": 100})
	call("kata_brief", map[string]any{"ref": ref, "comment_limit": 20})
	call("kata_search", map[string]any{"project": project.Name, "query": "export retry", "mode": "lexical"})
	after, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	require.Equal(t, before, after)
	afterIssues, err := env.DB.ListIssues(t.Context(), db.ListIssuesParams{ProjectID: project.ID})
	require.NoError(t, err)
	require.Equal(t, beforeIssues, afterIssues)
	require.Equal(t, beforeShow, call("kata_show", map[string]any{"ref": ref, "comment_limit": 100}))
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
	_, _, err := env.DB.ImportBatch(t.Context(), db.ImportBatchParams{ProjectID: selected.ID, Source: "fixture", Actor: "example-agent", Items: []db.ImportItem{
		{ExternalID: "open", Title: "export retry open", Author: "example-agent", Status: "open", CreatedAt: when, UpdatedAt: when},
		{ExternalID: "closed", Title: "export retry closed", Author: "example-agent", Status: "closed", CreatedAt: when, UpdatedAt: when, ClosedAt: &when},
	}})
	require.NoError(t, err)
	before, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	client, err := kataclient.NewWithHTTPClient(env.URL, env.HTTP)
	require.NoError(t, err)
	session := connectRawTestServerWithOptions(t, Options{Client: client, Scope: NewAllScope(), Actor: "example-agent", Version: "test"})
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
}
