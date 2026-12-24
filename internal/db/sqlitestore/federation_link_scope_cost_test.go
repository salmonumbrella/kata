package sqlitestore

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest/federationtest"
	"modernc.org/sqlite"
)

// pageConnector keeps every connection it opens so a test can total the pages
// a store method fetched, whichever pooled connection ran each statement.
type pageConnector struct {
	queuedConnector
	mu    sync.Mutex
	conns []sqliteConn
}

func (c *pageConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.queuedConnector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.conns = append(c.conns, conn.(*queuedConn).inner)
	return conn, nil
}

func (c *pageConnector) fetches(t *testing.T, reset bool) int {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	total := 0
	for _, conn := range c.conns {
		for _, op := range []sqlite.DBStatusOp{sqlite.DBStatusCacheHit, sqlite.DBStatusCacheMiss} {
			n, _, err := conn.(sqlite.DBStatus).Status(op, reset)
			require.NoError(t, err)
			total += n
		}
	}
	return total
}

// A link push replays the history of the two issues it links. Measured
// against a title edit, which replays one issue and no links, it must fetch
// about as many extra pages on a project with ten times the history: only the
// deeper indexes may add a few.
func TestFederationLinkPushPagesDoNotGrowWithHistory(t *testing.T) {
	measure := func(issues int) (link, edit int) {
		t.Helper()
		d, err := Open(t.Context(), t.TempDir()+"/hub.db")
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, d.Close()) })
		history := federationtest.SeedFederationLinkHistory(t, d, issues)
		drv, err := registeredSQLiteDriver()
		require.NoError(t, err)
		capture := &pageConnector{dsn: "file:" + sqliteURIPath(d.Path()) + "?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)", driver: drv, queue: newWriteQueue()}
		original := d.DB
		d.DB = sql.OpenDB(capture)
		t.Cleanup(func() { require.NoError(t, original.Close()) })
		push := func(p db.FederationIngestParams) int {
			t.Helper()
			capture.fetches(t, true)
			result, err := d.IngestFederationEvents(t.Context(), p)
			require.NoError(t, err)
			require.Equal(t, 1, result.Accepted)
			return capture.fetches(t, false)
		}
		// A push on a connection that has not read the schema yet pays for
		// reading it, so each kind runs once unmeasured and the lower of two
		// measured pushes counts.
		push(history.LinkPush(t, history.Issues[20], history.Issues[30]))
		push(history.EditPush(t, history.Issues[25]))
		link = min(
			push(history.LinkPush(t, history.Issues[41], history.Issues[52])),
			push(history.LinkPush(t, history.Issues[43], history.Issues[54])),
		)
		edit = min(
			push(history.EditPush(t, history.Issues[63])),
			push(history.EditPush(t, history.Issues[65])),
		)
		return link, edit
	}
	smallLink, smallEdit := measure(150)
	largeLink, largeEdit := measure(1500)
	t.Logf("page fetches with 150 issues: link %d, edit %d; with 1500 issues: link %d, edit %d", smallLink, smallEdit, largeLink, largeEdit)
	require.Less(t, largeLink-largeEdit, smallLink-smallEdit+60, "a link push must not read the history of issues it does not link")
}
