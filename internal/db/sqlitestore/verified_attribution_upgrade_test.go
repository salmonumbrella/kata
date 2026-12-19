package sqlitestore_test

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
)

// removeVerifiedAttributionSchema reconstructs the pre-63 events shape from a
// fresh database for tests exercising earlier in-place migrations.
func removeVerifiedAttributionSchema(t *testing.T, d *sqlitestore.Store) {
	t.Helper()
	_, err := d.ExecContext(t.Context(), `DROP INDEX idx_events_model_lookup_due;
		ALTER TABLE events DROP COLUMN model_lookup;
		ALTER TABLE events DROP COLUMN model_lookup_due;
		ALTER TABLE events DROP COLUMN model;
		ALTER TABLE events DROP COLUMN harness;
		ALTER TABLE events DROP COLUMN matched_by`)
	require.NoError(t, err)
}

func TestVerifiedAttributionUpgradeVersion62InPlace(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "kata.db")
	d, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	project, err := d.CreateProject(ctx, "upgrade-project")
	require.NoError(t, err)
	issue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Before upgrade", Author: "worker"})
	require.NoError(t, err)
	var beforeUID, beforePayload, beforeHash string
	require.NoError(t, d.QueryRowContext(ctx, `SELECT uid, payload, content_hash FROM events WHERE issue_id = ? ORDER BY id LIMIT 1`, issue.ID).Scan(&beforeUID, &beforePayload, &beforeHash))
	var freshIndex string
	require.NoError(t, d.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type='index' AND name='idx_events_model_lookup_due'`).Scan(&freshIndex))
	removeVerifiedAttributionSchema(t, d)
	_, err = d.ExecContext(ctx, `UPDATE meta SET value='62' WHERE key='schema_version'`)
	require.NoError(t, err)
	require.NoError(t, d.Close())

	require.True(t, sqlitestore.UpgradesInPlace(62))
	require.NoError(t, sqlitestore.UpgradeInPlace(ctx, path))
	d, err = sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Close() })
	version, err := d.SchemaVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, db.CurrentSchemaVersion(), version)
	var index, gotUID, payload, hash string
	require.NoError(t, d.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type='index' AND name='idx_events_model_lookup_due'`).Scan(&index))
	require.Equal(t, freshIndex, index)
	var lookup, due, model, harness, matched sql.NullString
	require.NoError(t, d.QueryRowContext(ctx, `SELECT uid, payload, content_hash, model_lookup, model_lookup_due, model, harness, matched_by FROM events WHERE uid = ?`, beforeUID).Scan(&gotUID, &payload, &hash, &lookup, &due, &model, &harness, &matched))
	require.Equal(t, beforeUID, gotUID)
	require.Equal(t, beforePayload, payload)
	require.Equal(t, beforeHash, hash)
	for _, value := range []sql.NullString{lookup, due, model, harness, matched} {
		require.False(t, value.Valid)
	}
}
