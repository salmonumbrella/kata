package sqlitestore_test

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/uid"
)

func TestOpen_AppliesPragmas(t *testing.T) { //nolint:paralleltest // sets KATA_TEST_FAST_SQLITE
	t.Setenv("KATA_TEST_FAST_SQLITE", "")

	d := openTestDB(t)

	var fk int
	require.NoError(t, d.QueryRowContext(t.Context(), "PRAGMA foreign_keys").Scan(&fk))
	assert.Equal(t, 1, fk)

	var mode string
	require.NoError(t, d.QueryRowContext(t.Context(), "PRAGMA journal_mode").Scan(&mode))
	assert.Equal(t, "wal", mode)
}

// TestOpen_OnFreshDBBootstrapsSchema confirms the new Open contract: a fresh
// path returns a handle whose meta table and schema_version row are already
// in place, courtesy of the bootstrap-on-Open transaction.
func TestOpen_OnFreshDBBootstrapsSchema(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "kata.db")
	d, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Close() })

	var n int
	require.NoError(t, d.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='meta'`).Scan(&n))
	assert.Equal(t, 1, n)

	v, err := d.SchemaVersion(ctx)
	require.NoError(t, err)
	assert.Equal(t, db.CurrentSchemaVersion(), v)
}

// TestOpen_IsIdempotentAfterBootstrap confirms that re-opening an
// already-bootstrapped DB succeeds and reports the same schema_version and
// instance_uid.
func TestOpen_IsIdempotentAfterBootstrap(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "kata.db")

	d1, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	uid1 := d1.InstanceUID()
	require.NoError(t, d1.Close())

	d2, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = d2.Close() })

	v, err := d2.SchemaVersion(ctx)
	require.NoError(t, err)
	assert.Equal(t, db.CurrentSchemaVersion(), v)
	assert.Equal(t, uid1, d2.InstanceUID())
}

func TestFederationCursorFenceMigrationUpgradesVersion53(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "kata.db")
	d, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	// A schema 53 database predates the schema 57 cron summary indexes.
	for _, name := range []string{"idx_events_cron_summary_v2", "idx_cron_runs_summary_v2"} {
		_, err = d.ExecContext(ctx, `DROP INDEX `+name)
		require.NoError(t, err)
	}
	_, err = d.ExecContext(ctx, `UPDATE meta SET value='53' WHERE key='schema_version'`)
	require.NoError(t, err)
	require.NoError(t, d.Close())
	require.NoError(t, sqlitestore.UpgradeInPlace(ctx, path))
	d, err = sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Close() })
	version, err := d.SchemaVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, db.CurrentSchemaVersion(), version)
}

// stageSchema56Bindings writes a physical schema-56 file: project_id carries
// the inline UNIQUE, there is no identity index, the first binding's status has
// recognizable values, and the id sequence remembers a deleted binding.
func stageSchema56Bindings(t *testing.T, path string) (first, removed db.IssueSyncBinding) {
	t.Helper()
	ctx := t.Context()
	d, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	project, err := d.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	other, err := d.CreateProject(ctx, "other-project")
	require.NoError(t, err)
	first, err = d.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: project.ID, Provider: "github", SourceKey: "github:example", RemoteID: "example", DisplayName: "Example", Config: []byte(`{}`), IntervalSeconds: 60})
	require.NoError(t, err)
	removed, err = d.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: other.ID, Provider: "github", SourceKey: "github:other", RemoteID: "other", DisplayName: "Other", Config: []byte(`{}`), IntervalSeconds: 60})
	require.NoError(t, err)
	_, err = d.ExecContext(ctx, `UPDATE issue_sync_status SET last_created=7, last_error='example failure' WHERE binding_id=?`, first.ID)
	require.NoError(t, err)
	_, err = d.ExecContext(ctx, `DELETE FROM issue_sync_bindings WHERE id=?`, removed.ID)
	require.NoError(t, err)
	require.NoError(t, d.Close())
	// The inline UNIQUE cannot be removed with DROP INDEX, so rebuild the table
	// with it and carry over the due index, trigger and original status key.
	raw, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = raw.Close() })
	raw.SetMaxOpenConns(1)
	var tableDDL, triggerDDL string
	require.NoError(t, raw.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE name='issue_sync_bindings'`).Scan(&tableDDL))
	require.NoError(t, raw.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE name='trg_issue_sync_identity_immutable'`).Scan(&triggerDDL))
	tableDDL = strings.Replace(tableDDL, "CREATE TABLE issue_sync_bindings", "CREATE TABLE legacy_issue_sync_bindings", 1)
	tableDDL = strings.Replace(tableDDL, "project_id       INTEGER NOT NULL REFERENCES", "project_id       INTEGER NOT NULL UNIQUE REFERENCES", 1)
	require.Contains(t, tableDDL, "NOT NULL UNIQUE")
	_, err = raw.ExecContext(ctx, tableDDL+`; INSERT INTO legacy_issue_sync_bindings SELECT * FROM issue_sync_bindings; DROP TABLE issue_sync_bindings; ALTER TABLE legacy_issue_sync_bindings RENAME TO issue_sync_bindings; CREATE INDEX idx_issue_sync_bindings_due ON issue_sync_bindings(enabled, project_id, interval_seconds); `+triggerDDL+`; UPDATE meta SET value='56' WHERE key='schema_version'`)
	require.NoError(t, err)
	// The copy reset the AUTOINCREMENT high-water mark to the highest surviving id.
	_, err = raw.ExecContext(ctx, `UPDATE sqlite_sequence SET seq=? WHERE name='issue_sync_bindings'`, removed.ID)
	require.NoError(t, err)
	return first, removed
}

// The schema 56 to 57 step rebuilds issue_sync_bindings in place. An injected
// foreign-key fault must roll the whole rebuild back to the schema-56 table,
// and the same file must then upgrade with its rows, ids, status, indexes,
// trigger and id high-water mark intact.
func TestUpgradeInPlaceRebuildsSchema56Bindings(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "kata.db")
	first, removed := stageSchema56Bindings(t, path)
	raw, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = raw.Close() })
	count := func(query string, args ...any) (n int) {
		t.Helper()
		require.NoError(t, raw.QueryRowContext(ctx, query, args...).Scan(&n))
		return n
	}
	catalogEntries := func(name string) int {
		return count(`SELECT count(*) FROM sqlite_master WHERE name=? AND tbl_name='issue_sync_bindings'`, name)
	}
	const tableDDL = `SELECT sql FROM sqlite_master WHERE name='issue_sync_bindings'`

	// Fault injection: a status row without its binding, which a database that
	// enforces foreign keys cannot hold. The rebuild's foreign-key check fails.
	_, err = raw.ExecContext(ctx, `INSERT INTO issue_sync_status(binding_id, project_id) VALUES(?, ?)`, first.ID+100, first.ProjectID)
	require.NoError(t, err)
	require.ErrorContains(t, sqlitestore.UpgradeInPlace(ctx, path), "foreign keys")
	var ddl, version string
	require.NoError(t, raw.QueryRowContext(ctx, tableDDL).Scan(&ddl))
	assert.Contains(t, ddl, "NOT NULL UNIQUE", "the failed rebuild must leave the schema-56 table")
	require.NoError(t, raw.QueryRowContext(ctx, `SELECT value FROM meta WHERE key='schema_version'`).Scan(&version))
	assert.Equal(t, "56", version)
	assert.Zero(t, catalogEntries("idx_issue_sync_bindings_identity"))
	assert.Equal(t, 1, catalogEntries("idx_issue_sync_bindings_due"))
	assert.Equal(t, 1, catalogEntries("trg_issue_sync_identity_immutable"))
	assert.Equal(t, 1, count(`SELECT count(*) FROM issue_sync_bindings WHERE id=?`, first.ID))
	assert.Equal(t, int(removed.ID), count(`SELECT seq FROM sqlite_sequence WHERE name='issue_sync_bindings'`))
	_, err = raw.ExecContext(ctx, `DELETE FROM issue_sync_status WHERE binding_id=?`, first.ID+100)
	require.NoError(t, err)

	require.NoError(t, sqlitestore.UpgradeInPlace(ctx, path))
	require.NoError(t, raw.QueryRowContext(ctx, tableDDL).Scan(&ddl))
	assert.NotContains(t, ddl, "NOT NULL UNIQUE")
	for _, name := range []string{"idx_issue_sync_bindings_identity", "idx_issue_sync_bindings_due", "trg_issue_sync_identity_immutable"} {
		assert.Equal(t, 1, catalogEntries(name), name)
	}
	assert.Equal(t, 1, count(`SELECT count(*) FROM pragma_foreign_key_list('issue_sync_status') WHERE "table"='issue_sync_bindings' AND "from"='binding_id' AND on_delete='CASCADE'`))
	assert.Zero(t, count(`SELECT count(*) FROM pragma_foreign_key_check`))

	d, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Close() })
	retained, err := d.IssueSyncBindingByID(ctx, first.ID)
	require.NoError(t, err)
	assert.Equal(t, first.SourceKey, retained.SourceKey)
	status, err := d.IssueSyncStatusByBinding(ctx, first.ID)
	require.NoError(t, err)
	assert.Equal(t, 7, status.LastCreated)
	assert.Equal(t, "example failure", status.LastError)
	second, err := d.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: first.ProjectID, Provider: "todoist", SourceKey: "todoist:example", RemoteID: "example", DisplayName: "Example", Config: []byte(`{}`), IntervalSeconds: 60})
	require.NoError(t, err)
	assert.Greater(t, second.ID, removed.ID, "the id of a deleted binding must not be reused")
	_, err = d.ExecContext(ctx, `INSERT INTO issue_sync_bindings(project_id, provider, source_key, remote_id, display_name, interval_seconds) VALUES(?, 'github', 'github:example', 'example', 'Example', 60)`, first.ProjectID)
	require.ErrorContains(t, err, "UNIQUE")
	_, err = d.ExecContext(ctx, `UPDATE issue_sync_bindings SET provider='linear' WHERE id=?`, first.ID)
	require.ErrorContains(t, err, "immutable")
	_, err = d.ExecContext(ctx, `DELETE FROM issue_sync_bindings WHERE id=?`, second.ID)
	require.NoError(t, err)
	var statuses int
	require.NoError(t, d.QueryRowContext(ctx, `SELECT count(*) FROM issue_sync_status WHERE binding_id=?`, second.ID).Scan(&statuses))
	assert.Zero(t, statuses, "deleting a binding must still cascade to its status")
}

func TestOpen_RejectsVersionZeroExistingTables(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "kata.db")

	d, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	_, err = d.ExecContext(ctx, `UPDATE meta SET value='0' WHERE key='schema_version'`)
	require.NoError(t, err)
	require.NoError(t, d.Close())

	reopened, err := sqlitestore.Open(ctx, path)
	assert.Nil(t, reopened)
	require.Error(t, err)
	assert.ErrorIs(t, err, sqlitestore.ErrSchemaCutoverRequired)
}

func TestSchema_ProjectNameRejectsHash(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	_, err := d.ExecContext(t.Context(),
		`INSERT INTO projects(uid, name) VALUES('01HZNQ7VFPK1XGD8R5MABCD4EX', 'has#hash')`,
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "CHECK")
}

func TestSchemaVersion(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	v, err := d.SchemaVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, db.CurrentSchemaVersion(), v)
}

func TestOpen_TimestampColumnsScanIntoTime(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)

	projectUID, err := uid.New()
	require.NoError(t, err)
	_, err = d.ExecContext(t.Context(), `INSERT INTO projects(uid, name) VALUES(?,'x')`, projectUID)
	require.NoError(t, err)

	rows, err := d.QueryContext(t.Context(), `SELECT created_at FROM projects`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	require.True(t, rows.Next())
	var ts any
	require.NoError(t, rows.Scan(&ts))
	// modernc.org/sqlite returns time.Time for DATETIME columns
	_, ok := ts.(interface{ Year() int })
	assert.True(t, ok, "expected time.Time, got %T", ts)
}

func TestCheckpointTruncatesWAL(t *testing.T) { //nolint:paralleltest // sets KATA_TEST_FAST_SQLITE
	t.Setenv("KATA_TEST_FAST_SQLITE", "")

	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "kata.db")
	d, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Close() })
	d.SetMaxOpenConns(1)

	_, err = d.ExecContext(ctx, `PRAGMA wal_autocheckpoint=0`)
	require.NoError(t, err)
	_, err = d.ExecContext(ctx, `CREATE TABLE checkpoint_noise(id INTEGER PRIMARY KEY, body BLOB)`)
	require.NoError(t, err)
	_, err = d.ExecContext(ctx, `
		WITH RECURSIVE seq(x) AS (
			SELECT 1
			UNION ALL
			SELECT x + 1 FROM seq WHERE x < 128
		)
		INSERT INTO checkpoint_noise(body)
		SELECT randomblob(4096) FROM seq`)
	require.NoError(t, err)

	before, err := os.Stat(path + "-wal")
	require.NoError(t, err)
	require.Positive(t, before.Size(), "test setup must create WAL frames")

	require.NoError(t, d.Checkpoint(ctx))

	after, err := os.Stat(path + "-wal")
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	require.NoError(t, err)
	assert.Zero(t, after.Size(), "TRUNCATE checkpoint should leave no WAL bytes")
}

func TestOpenUsesFastSQLitePragmasWhenTestHarnessRequestsIt(t *testing.T) { //nolint:paralleltest // sets KATA_TEST_FAST_SQLITE
	t.Setenv("KATA_TEST_FAST_SQLITE", "1")

	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "kata.db")
	d, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Close() })

	var mode string
	require.NoError(t, d.QueryRowContext(t.Context(), "PRAGMA journal_mode").Scan(&mode))
	assert.Equal(t, "wal", mode)

	var sync int
	require.NoError(t, d.QueryRowContext(t.Context(), "PRAGMA synchronous").Scan(&sync))
	assert.Zero(t, sync)

	var tempStore int
	require.NoError(t, d.QueryRowContext(t.Context(), "PRAGMA temp_store").Scan(&tempStore))
	assert.Equal(t, 2, tempStore)
}

func TestOpenURICharactersUseExactPath(t *testing.T) {
	ctx := t.Context()
	t.Setenv("KATA_HOME", t.TempDir())
	names := []string{"example#database.db", "example%2Fdatabase.db"}
	if runtime.GOOS != "windows" {
		names = append(names, "example?mode=ro.db")
	}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), name)
			store, err := sqlitestore.Open(ctx, path)
			require.NoError(t, err)
			project, err := store.CreateProject(ctx, "example-project")
			require.NoError(t, err)
			instance := store.InstanceUID()
			require.NoError(t, store.Close())
			info, err := os.Stat(path)
			require.NoError(t, err)
			require.Positive(t, info.Size(), "the exact path, including URI punctuation, holds the database")
			store, err = sqlitestore.Open(ctx, path, db.ReadOnly())
			require.NoError(t, err)
			defer func() { require.NoError(t, store.Close()) }()
			restored, err := store.ProjectByID(ctx, project.ID)
			require.NoError(t, err)
			require.Equal(t, project.UID, restored.UID)
			var restoredInstance string
			require.NoError(t, store.QueryRowContext(ctx, `SELECT value FROM meta WHERE key='instance_uid'`).Scan(&restoredInstance))
			require.Equal(t, instance, restoredInstance)
		})
	}
}
