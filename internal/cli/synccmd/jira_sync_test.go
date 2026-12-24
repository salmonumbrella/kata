package synccmd

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/realdaemon"
)

func TestJiraSyncCommands(t *testing.T) {
	var paths []string
	env, dir := notionCLIHTTP(t, func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		if strings.HasSuffix(r.URL.Path, "/enable") {
			var body map[string]any
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			require.Equal(t, "two-way", body["status_sync"])
			require.Equal(t, map[string]any{"project": "EXAMPLE", "issue_type": "Task", "closed_status": "Done", "open_status": "1", "since": "2026-01-01", "resolution": "Fixed", "title_prefix": false}, body["config"])
		}
		response := cliNotionResponse()
		binding := response["binding"].(map[string]any)
		binding["provider"] = "jira"
		binding["source_key"] = "jira:https://jira.example/10000"
		binding["remote_id"] = "10000"
		binding["config"] = map[string]any{"base_url": "https://jira.example", "project_id": "10000", "closed_status_id": "2", "open_status_id": "1", "issue_type_id": "10", "since": "2026-01-01", "resolution": "Fixed", "title_prefix": false}
		response["status"].(map[string]any)["provider"] = "jira"
		require.NoError(t, json.NewEncoder(w).Encode(response))
	})
	require.Contains(t, realdaemon.RunCLI(t, env, dir, "sync", "jira", "enable", "--jira-project", "EXAMPLE", "--status-sync=two-way", "--issue-type", "Task", "--closed-status", "Done", "--open-status", "1", "--since", "2026-01-01", "--resolution=Fixed", "--title-prefix=false"), "Jira sync enabled")
	require.Contains(t, realdaemon.RunCLI(t, env, dir, "--agent", "sync", "jira", "once"), "OK jira-sync action=once")
	status := realdaemon.RunCLI(t, env, dir, "sync", "jira", "status")
	for _, line := range []string{"Jira URL: https://jira.example", "Jira project: 10000", "Closed target: 2", "Open target: 1", "Issue type: 10", "Since: 2026-01-01", "Resolution: Fixed", "Title prefix: false"} {
		require.Contains(t, status, line)
	}
	require.Contains(t, realdaemon.RunCLI(t, env, dir, "sync", "jira", "disable"), "Jira sync disabled")
	require.Len(t, paths, 4)
	for _, path := range paths {
		require.Contains(t, path, "/issue-sync/jira/")
	}
}
