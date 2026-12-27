package endtoend

import (
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/testenv"
)

func TestUnassignMineProject(t *testing.T) {
	for _, mode := range []string{"local", "spoke"} {
		t.Run(mode, func(t *testing.T) {
			const a = "00000000-0000-4000-8000-000000000001"
			const b = "00000000-0000-4000-8000-000000000002"
			for _, key := range []string{"CODEX_THREAD_ID", "CODEX_SESSION_ID", "KATA_TRANSCRIPT_AGENT", "KATA_TRANSCRIPT_SESSION_ID"} {
				t.Setenv(key, "")
			}
			hub := testenv.New(t)
			hubDir, pid := realdaemon.InitLocalBoundWorkspace(t, hub, "sample")
			env, dir := hub, hubDir
			if mode == "spoke" {
				env, dir = releaseSpoke(t, hub, pid)
			}
			run := func(session string, args ...string) string {
				t.Helper()
				t.Setenv("CLAUDE_CODE_SESSION_ID", session)
				return realdaemon.RunCLI(t, env, dir, append([]string{"--as", "bot"}, args...)...)
			}
			read := func(uid string) db.Issue {
				t.Helper()
				issue, err := hub.DB.IssueByUID(t.Context(), uid, db.IncludeDeletedNo)
				require.NoError(t, err)
				return issue
			}
			p := realdaemon.CreateIssueViaHTTPFull(t, env, dir, "P")
			q := realdaemon.CreateIssueViaHTTPFull(t, env, dir, "Q")
			r := realdaemon.CreateIssueViaHTTPFull(t, env, dir, "R")
			s := realdaemon.CreateIssueViaHTTPFull(t, env, dir, "S")
			run(a, "assign", r.ShortID, "bot")
			run(a, "claim", p.ShortID, "--ttl", "1h")
			run(a, "claim", q.ShortID, "--ttl", "1h")
			run(b, "claim", s.ShortID, "--ttl", "1h")
			before := []db.Issue{read(p.UID), read(q.UID), read(r.UID), read(s.UID)}
			require.Nil(t, before[2].AssignmentExpiresOn)
			require.NotNil(t, before[3].AssignmentExpiresOn)
			t.Setenv("CLAUDE_CODE_SESSION_ID", "")
			_, err := realdaemon.RunCLICapture(t, env, dir, "--as", "bot", "unassign", "--mine")
			clitest.RequireCLIError(t, err, cli.ExitValidation)
			for _, issue := range before {
				require.Equal(t, issue, read(issue.UID))
			}
			out := run(a, "unassign", "--mine")
			for _, issue := range before[:2] {
				require.Contains(t, out, "#"+issue.ShortID+" unassigned")
				after := read(issue.UID)
				require.Nil(t, after.Owner)
				require.Nil(t, after.AssignmentExpiresOn)
			}
			for _, issue := range before[2:] {
				require.Equal(t, issue, read(issue.UID))
			}
			if mode == "spoke" {
				// Take Q directly on the hub while the spoke still lists A's claim.
				run(a, "claim", q.ShortID, "--ttl", "1h")
				t.Setenv("CLAUDE_CODE_SESSION_ID", b)
				realdaemon.RunCLI(t, hub, hubDir, "--as", "bot", "claim", q.UID, "--force", "--ttl", "2h")
				taken := read(q.UID)
				t.Setenv("CLAUDE_CODE_SESSION_ID", a)
				out, err = realdaemon.RunCLICapture(t, env, dir, "--as", "bot", "unassign", "--mine")
				clitest.RequireCLIError(t, err, cli.ExitConflict)
				require.Contains(t, out, "#"+q.ShortID+" skipped")
				require.Equal(t, taken, read(q.UID))
			}
		})
	}
}

func releaseSpoke(t *testing.T, hub *testenv.Env, pid int64) (*testenv.Env, string) {
	t.Helper()
	hubProject, err := hub.DB.ProjectByID(t.Context(), pid)
	require.NoError(t, err)
	_, err = hub.DB.EnableProjectFederation(t.Context(), pid, "bot")
	require.NoError(t, err)
	spoke := testenv.New(t, func(cfg *httpd.Config) {
		cfg.FederationPushPending = federation.DirectSpokePushPending(cfg.DB, cfg.Publish().Events)
	})
	project, err := spoke.DB.CreateProjectWithUID(t.Context(), "spoke-project", hubProject.UID)
	require.NoError(t, err)
	dir := t.TempDir()
	require.NoError(t, config.WriteProjectConfig(dir, project.Name))
	_, err = spoke.DB.AttachAlias(t.Context(), project.ID, "local://"+dir, "local")
	require.NoError(t, err)
	_, err = spoke.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: hub.URL,
		HubProjectID: hubProject.ID, HubProjectUID: hubProject.UID,
		ReplayHorizonEventID: 1, Actor: "bot", Enabled: true, PushEnabled: true,
	})
	require.NoError(t, err)
	enrollment, err := hub.DB.CreateFederationEnrollment(t.Context(), db.CreateFederationEnrollmentParams{
		SpokeInstanceUID: spoke.DB.InstanceUID(), ProjectID: &hubProject.ID, Capabilities: "claim,push", Actor: "bot",
	})
	require.NoError(t, err)
	cred := config.FederationCredential{
		HubURL: hub.URL, HubProjectID: hubProject.ID, Token: enrollment.Token, Capabilities: "claim,push",
	}
	require.NoError(t, config.WriteFederationCredential(project.UID, cred))

	return spoke, dir
}
