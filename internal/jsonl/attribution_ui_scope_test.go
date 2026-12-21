package jsonl

import (
	"bytes"
	"path/filepath"
	"testing"

	"go.kenn.io/kata/internal/db/pgstore/pgstoretest"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/db/sqlitestore"
)

// Local browser cursors and queued baseline work belong to owner backups only.
func TestAttributionUIResetExportScope(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			var store transitionScopeStore
			if backend == "sqlite" {
				native, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "scope.db"))
				require.NoError(t, err)
				store = native
			} else {
				dsn, cleanup := pgstoretest.NewDatabase(t, t.Context())
				t.Cleanup(cleanup)
				native, err := pgstore.Open(t.Context(), dsn)
				require.NoError(t, err)
				store = native
			}
			t.Cleanup(func() { _ = store.Close() })
			selected, err := store.CreateProject(t.Context(), "selected-project")
			require.NoError(t, err)
			private, err := store.CreateProject(t.Context(), "private-project")
			require.NoError(t, err)
			var keys []string
			var otherPurgeUID string
			for _, project := range []db.Project{selected, private} {
				ctx := t.Context()
				issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "remove", Author: "worker"})
				require.NoError(t, err)
				_, err = store.EnableProjectFederation(ctx, project.ID, "worker")
				require.NoError(t, err)
				purge, err := store.PurgeIssue(db.WithDeferredPurgeBaseline(ctx), issue.ID, "worker", nil)
				require.NoError(t, err)
				keys = append(keys, db.PurgeBaselineMetadataPrefix+project.UID)
				if project.ID == private.ID {
					otherPurgeUID = purge.UID
					// A metadata read can already cover an outstanding marker.
					// Both stale and pending work must stay out of portable exports.
					_, err := store.ReadFederation(ctx, db.FederationReadParams{
						ProjectID: project.ID, Metadata: true, Features: db.SupportedEventFeatures,
					})
					require.NoError(t, err)
				}
				for _, prefix := range []string{db.AttributionUIResetMetadataPrefix, db.ProjectStreamResetMetadataPrefix} {
					key := prefix + project.UID
					keys = append(keys, key)
					q := `INSERT INTO meta(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`
					if backend == "postgres" {
						q = `INSERT INTO meta(key,value) VALUES($1,$2) ON CONFLICT(key) DO UPDATE SET value=excluded.value`
					}
					_, err = store.ExecContext(t.Context(), q, key, "777")
					require.NoError(t, err)
				}
			}
			for _, cutover := range []bool{false, true} {
				if cutover && backend == "postgres" {
					continue
				}
				name := "native"
				if cutover {
					name = "cutover"
				}
				t.Run(name, func(t *testing.T) {
					var output bytes.Buffer
					opts := ExportOptions{ProjectID: selected.ID}
					if cutover {
						err = exportForCutover(t.Context(), store, &output, opts)
					} else {
						err = Export(t.Context(), store, &output, opts)
					}
					require.NoError(t, err)
					for _, key := range keys {
						require.NotContains(t, output.String(), key, "project exports exclude even their own local reset state")
					}
					require.NotEmpty(t, otherPurgeUID)
					require.NotContains(t, output.String(), otherPurgeUID)
					output.Reset()
					if cutover {
						err = exportForCutover(t.Context(), store, &output, ExportOptions{})
					} else {
						err = Export(t.Context(), store, &output, ExportOptions{})
					}
					require.NoError(t, err)
					for _, key := range keys {
						require.Contains(t, output.String(), key, "owner backups retain durable local state")
					}
				})
			}
		})
	}
}
