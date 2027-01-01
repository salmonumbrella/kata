package storetest

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/replica"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
)

// Rejoin negotiates unresolved local history before changing the binding.
// A successful rejoin does not authorize new spoke-owned native definitions.
func TestRejoinRetainedChecklistFeatures(t *testing.T) {
	for _, tc := range []struct {
		name         string
		template     bool
		acknowledged bool
	}{
		{name: "retained", template: true},
		{name: "acknowledged", template: true, acknowledged: true},
		{name: "ordinary"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			projectAccessBackends(t, func(t *testing.T, store db.Storage) {
				ctx := t.Context()
				project, _, job, _ := dbtest.RecurringFixture(t, store, "all")
				var retained db.Event
				if tc.template {
					job, retained = dbtest.ReplaceRecurringChecklist(t, store, job, []string{"Count", "Reconcile"})
					require.Equal(t, store.InstanceUID(), retained.OriginInstanceUID)
					job, _ = dbtest.ReplaceRecurringChecklist(t, store, job, nil)
					if tc.acknowledged {
						tx, err := store.(daemontest.StorageWithTx).BeginTx(ctx, nil)
						require.NoError(t, err)
						if err := db.RecordFederationAcknowledgedEvents(ctx, tx, project.ID, []string{retained.UID}); err != nil {
							require.NoError(t, tx.Rollback())
							t.Fatal(err)
						}
						require.NoError(t, tx.Commit())
					}
				}
				current, err := store.CronJob(ctx, project.ID, job.UID)
				require.NoError(t, err)
				require.Equal(t, job.DefinitionEventUID, current.DefinitionEventUID)
				require.Nil(t, current.Definition.Issue.Checklist)
				project, err = store.ProjectByID(ctx, project.ID)
				require.NoError(t, err)
				before, err := store.EventsAfter(ctx, db.EventsAfterParams{ProjectID: project.ID, Limit: 100})
				require.NoError(t, err)
				require.Less(t, len(before), 100)
				if tc.template {
					require.Contains(t, before, retained)
				}
				watermark, err := store.MaxEventID(ctx)
				require.NoError(t, err)
				const feature = db.CronRecurringChecklistEventFeature
				var features atomic.Value
				features.Store(strings.Replace(db.SupportedEventFeatures, feature, "", 1))
				var gets atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					gets.Add(1)
					w.Header().Set(db.EventFeaturesHeader, features.Load().(string))
					_, _ = fmt.Fprintf(w, `{"project_id":42,"project_uid":%q}`, project.UID)
				}))
				t.Cleanup(server.Close)
				params := daemontest.RejoinParams(project, server.URL)
				params.HubClientFactory = func(context.Context, config.FederationCredential) (*http.Client, error) {
					return server.Client(), nil
				}
				credentials := daemontest.NewReplicaCredentialStore()
				credentials.Put(project.UID, params.Credential)
				counted := &countingPushStore{StorageWithTx: store.(daemontest.StorageWithTx)}
				result, err := replica.EnsureFederationReplica(ctx, counted, credentials, nil, params)
				if tc.template && !tc.acknowledged {
					require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
					require.ErrorContains(t, err, feature)
					require.EqualValues(t, 1, gets.Load())
					require.Zero(t, counted.calls)
					_, err = store.FederationBindingByProject(ctx, project.ID)
					require.ErrorIs(t, err, db.ErrNotFound)
					unchanged, err := store.ProjectByID(ctx, project.ID)
					require.NoError(t, err)
					require.Equal(t, project, unchanged)
					credential, found, err := credentials.FederationCredential(ctx, project.UID)
					require.NoError(t, err)
					require.True(t, found)
					require.Equal(t, params.Credential, credential)
					require.Zero(t, credentials.StoreCalls)
					require.Zero(t, credentials.RekeyCalls)
					require.Zero(t, credentials.ReplaceCalls)
					require.Zero(t, credentials.DeleteCallCount())
					after, err := store.EventsAfter(ctx, db.EventsAfterParams{ProjectID: project.ID, Limit: 100})
					require.NoError(t, err)
					require.Equal(t, before, after)
					last, err := store.MaxEventID(ctx)
					require.NoError(t, err)
					require.Equal(t, watermark, last)
					features.Store(db.SupportedEventFeatures)
					result, err = replica.EnsureFederationReplica(ctx, counted, credentials, nil, params)
					require.NoError(t, err)
					require.EqualValues(t, 2, gets.Load())
				} else {
					require.NoError(t, err)
					require.Zero(t, gets.Load(), "ordinary or acknowledged history needs no feature probe")
				}
				require.Zero(t, counted.calls, "preflight must not paginate pending events")
				require.Equal(t, project.UID, result.Project.UID)
				binding, err := store.FederationBindingByProject(ctx, project.ID)
				require.NoError(t, err)
				require.True(t, binding.PushEnabled)
				require.Zero(t, binding.PushCursorEventID)
				if tc.template {
					stored, err := store.EventsByUIDs(ctx, project.ID, []string{retained.UID})
					require.NoError(t, err)
					require.Len(t, stored, 1)
					require.Equal(t, retained.ContentHash, stored[0].ContentHash)
					require.Equal(t, retained.Payload, stored[0].Payload)
				}
			})
		})
	}
}
