package mcpserver

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
	kataclient "go.kenn.io/kata/pkg/client"
)

func TestMCPIdentityMismatchStopsAllWrites(t *testing.T) {
	guide, ok := SkillMarkdown("identity")
	require.True(t, ok)
	require.Contains(t, strings.Join(strings.Fields(guide), " "), "On mismatch, failed authentication, unavailable endpoint or uncertainty, stop before any write.")
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-fixture"), testenv.WithRequireTokenIdentity())
	project, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	other, err := env.DB.CreateProject(t.Context(), "other-project")
	require.NoError(t, err)
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Selected fixture", Author: "seed"})
	require.NoError(t, err)
	sibling, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: other.ID, Title: "Sibling fixture", Author: "seed"})
	require.NoError(t, err)
	for _, grant := range []struct{ token, actor string }{{"wrong-fixture-token", "other-agent"}, {"right-fixture-token", "intended-agent"}} {
		_, _, err = env.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{PlaintextToken: grant.token, Actor: grant.actor, AdminActor: db.BootstrapActor})
		require.NoError(t, err)
	}
	before, err := env.DB.EventsAfter(t.Context(), db.EventsAfterParams{Limit: 100})
	require.NoError(t, err)
	for _, token := range []string{"wrong-fixture-token", "right-fixture-token"} {
		client, err := kataclient.NewWithBearer(t.Context(), env.URL, token)
		require.NoError(t, err)
		session := connectTestServerWithOptions(t, Options{Client: client, Scope: NewAllScope(), Actor: "intended-agent", Version: "test"})
		system := callAdministrationTool(t, session, "kata_system", map[string]any{})
		callAdministrationTool(t, session, "kata_show", map[string]any{"ref": project.Name + "#" + issue.ShortID})
		if system["authenticated_actor"] != "intended-agent" {
			after, err := env.DB.EventsAfter(t.Context(), db.EventsAfterParams{Limit: 100})
			require.NoError(t, err)
			require.Len(t, after, len(before))
			current, err := env.DB.IssueByID(t.Context(), issue.ID)
			require.NoError(t, err)
			require.Nil(t, current.Owner)
			continue // Following the guide, neither create nor claim is attempted.
		}
		callAdministrationTool(t, session, "kata_claim", map[string]any{"ref": project.Name + "#" + issue.ShortID, "if_unowned": true, "ttl_seconds": 120})
	}
	current, err := env.DB.IssueByID(t.Context(), issue.ID)
	require.NoError(t, err)
	require.NotNil(t, current.Owner)
	require.Equal(t, "intended-agent", *current.Owner)
	untouched, err := env.DB.IssueByID(t.Context(), sibling.ID)
	require.NoError(t, err)
	require.Nil(t, untouched.Owner)
}
