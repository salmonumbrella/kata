package db

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHistoryWindowPlan(t *testing.T) {
	require.Contains(t, sqliteCronPlan(t, historyWindowProbe, "a", "b"), "idx_history_created")
	require.Contains(t, sqliteCronPlan(t, historyWindowProbe+" AND project_id=$3", "a", "b", 1), "idx_history_project (project_id=? AND created_at")
}
