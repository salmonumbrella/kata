package dbtest

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func statusBindingFixture(t *testing.T, store db.Storage) func(string) db.IssueSyncBinding {
	t.Helper()
	project, err := store.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	return func(config string) db.IssueSyncBinding {
		t.Helper()
		binding, err := store.UpsertIssueSyncBinding(t.Context(), db.UpsertIssueSyncBindingParams{
			ProjectID: project.ID, Provider: "notion", SourceKey: "notion:example-source",
			RemoteID: "example-source", DisplayName: "Example tasks", Config: []byte(config), IntervalSeconds: 60,
		})
		require.NoError(t, err)
		return binding
	}
}

// Status-only changes keep the content cursor when no close needs another import.
func checkIssueStatusSettingsKeepContentCursor(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	sqlStore := store.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	})
	upsert := statusBindingFixture(t, store)
	binding := upsert(`{"complete_group_id":"g-done"}`)
	setCursor := func() {
		_, err := sqlStore.ExecContext(ctx, `UPDATE issue_sync_bindings SET last_cursor_at=$1 WHERE id=$2`, "2026-09-29T12:00:00.000Z", binding.ID)
		require.NoError(t, err)
	}
	setCursor()
	for _, config := range []string{
		`{"complete_group_id":"g-done","status_sync":"one-way"}`,
		`{"complete_group_id":"g-done","status_sync":"two-way","todo_group_id":"g-todo"}`,
		`{"complete_group_id":"g-done","status_sync":"two-way","todo_group_id":"g-todo","closed_status_id":"done","open_status_id":"ready","closed_state_id":"s-done","open_state_id":"s-open"}`,
	} {
		binding = upsert(config)
		require.NotNil(t, binding.LastCursorAt, "status settings keep the content cursor: %s", config)
	}
	binding = upsert(`{"complete_group_id":"g-other","status_sync":"two-way","todo_group_id":"g-todo"}`)
	require.Nil(t, binding.LastCursorAt, "completion classification is content config")
	setCursor()
	binding = upsert(`{"complete_group_id":"g-other","status_sync":"two-way","todo_group_id":"g-todo","title_prefix":false}`)
	require.Nil(t, binding.LastCursorAt, "content settings reset the cursor")
	return nil
}
