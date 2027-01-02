package storetest

import (
	"testing"

	"github.com/stretchr/testify/require"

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
				local, _, cred := joinDirectSpoke(t, hub, spoke, server.URL, project, root, "spoke-project")
				sync[i] = func() {
					t.Helper()
					binding, err := spoke.FederationBindingByProject(ctx, local.ID)
					require.NoError(t, err)
					require.NoError(t, federation.SyncFederationOnce(ctx, spoke, binding, cred))
				}
			}
			var tasks [2]db.Issue
			for i, title := range []string{"Export slow", "Export takes minutes"} {
				tasks[i], _, err = hub.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: title, Author: "member"})
				require.NoError(t, err)
			}
			for i, spoke := range spokes {
				sync[i]()
				local, err := spoke.IssueByUID(ctx, tasks[i].UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				_, _, _, err = spoke.CloseIssue(ctx, local.ID, "duplicate", "member", "same work", []db.Evidence{{Type: "duplicate-of", IssueRef: tasks[1-i].UID}})
				require.NoError(t, err)
			}
			// Push both closes, then pull the repair on both spokes.
			for range 2 {
				for _, syncOnce := range sync {
					syncOnce()
				}
			}

			var statuses []string
			for _, task := range tasks {
				current, err := hub.IssueByUID(ctx, task.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				statuses = append(statuses, current.Status)
				for _, spoke := range spokes {
					got, err := spoke.IssueByUID(ctx, task.UID, db.IncludeDeletedNo)
					require.NoError(t, err)
					require.Equal(t, current.Status, got.Status, task.UID)
				}
			}
			require.ElementsMatch(t, []string{"open", "closed"}, statuses)
		})
	}
}
