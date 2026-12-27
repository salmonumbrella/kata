package db

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReadReservationsSkipsChildlessClaimHistory(t *testing.T) {
	ctx := t.Context()
	work := &referenceWork{}
	pool := sql.OpenDB(referenceConnector{work})
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = pool.Close() })
	for _, query := range []string{
		`CREATE TABLE issues(id INTEGER PRIMARY KEY, uid TEXT, assignment_expires_on TEXT, deleted_at TEXT)`,
		`CREATE TABLE links(to_issue_id INTEGER, type TEXT)`,
		`CREATE TABLE events(uid TEXT, origin_instance_uid TEXT, type TEXT, issue_uid TEXT, hlc_physical_ms INTEGER, hlc_counter INTEGER, payload TEXT)`,
		`INSERT INTO issues VALUES(1, 'leaf', '2035-01-01T01:00:00Z', NULL)`,
		`INSERT INTO links VALUES(1, 'blocks')`,
	} {
		_, err := pool.ExecContext(ctx, query)
		require.NoError(t, err)
	}
	work.queries = 0
	_, err := ReadReservations(ctx, pool, ReadyIssuesFilter{Unowned: true}, "2035-01-01T00:00:00Z")
	require.NoError(t, err)
	require.Equal(t, 1, work.queries)
}
