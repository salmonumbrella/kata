package storetest

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
)

func TestSyncedCloseLoop(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			hub := nativeStore(t, backend)
			server := nativeHTTP(t, hub)
			project, err := hub.CreateProject(ctx, "hub-project")
			require.NoError(t, err)
			root, err := hub.EnableProjectFederation(ctx, project.ID, "member")
			require.NoError(t, err)
			spokes := []db.Storage{nativeStore(t, backend), nativeStore(t, backend)}
			var sync [2]func()
			for i, spoke := range spokes {
				grant, err := hub.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{ProjectID: &project.ID, SpokeInstanceUID: spoke.InstanceUID(), Capabilities: "pull,push", Actor: "member"})
				require.NoError(t, err)
				local, err := spoke.CreateProjectWithUID(ctx, "spoke-project", project.UID)
				require.NoError(t, err)
				_, err = spoke.UpsertFederationBinding(ctx, db.FederationBinding{
					ProjectID: local.ID, Role: db.FederationRoleSpoke, HubURL: server.URL, HubProjectID: project.ID, HubProjectUID: project.UID,
					ReplayHorizonEventID: root.ReplayHorizonEventID, Enabled: true, PushEnabled: true, Actor: "member",
				})
				require.NoError(t, err)
				sync[i] = func() {
					t.Helper()
					binding, err := spoke.FederationBindingByProject(ctx, local.ID)
					require.NoError(t, err)
					require.NoError(t, federation.SyncFederationOnce(ctx, spoke, binding, config.FederationCredential{HubURL: server.URL, HubProjectID: project.ID, Token: grant.Token}))
				}
			}
			for first := range 2 {
				var tasks [2]db.Issue
				for i, title := range []string{"Export slow", "Export takes minutes"} {
					tasks[i], _, err = hub.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: title, Author: "member"})
					require.NoError(t, err)
				}
				for i, spoke := range spokes {
					sync[i]()
					local, err := spoke.IssueByUID(ctx, tasks[i].UID, db.IncludeDeletedNo)
					require.NoError(t, err)
					tasks[i], _, _, err = spoke.CloseIssue(ctx, local.ID, "duplicate", "member", "same work", []db.Evidence{{Type: "duplicate-of", IssueRef: tasks[1-i].UID}})
					require.NoError(t, err)
				}
				sync[first]()
				sync[1-first]()
				sync[0]()
				sync[1]()
				want := []string{"closed", "open"}
				if tasks[0].ClosedAt.After(*tasks[1].ClosedAt) || (tasks[0].ClosedAt.Equal(*tasks[1].ClosedAt) && tasks[0].UID > tasks[1].UID) {
					want[0], want[1] = want[1], want[0]
				}
				for _, store := range []db.Storage{hub, spokes[0], spokes[1]} {
					for i, task := range tasks {
						got, err := store.IssueByUID(ctx, task.UID, db.IncludeDeletedNo)
						require.NoError(t, err)
						require.Equal(t, want[i], got.Status)
					}
				}
			}
		})
	}
}
