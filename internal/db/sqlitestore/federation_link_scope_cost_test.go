package sqlitestore

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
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

// linkCostHub opens a seeded store whose page fetches can be totalled.
func linkCostHub(t *testing.T, issues int, seed func(*testing.T, db.Storage, int) dbtest.FederationLinkHistory) (*Store, *dbtest.FederationLinkHistory, func(func()) int) {
	t.Helper()
	d, err := Open(t.Context(), t.TempDir()+"/hub.db")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	history := seed(t, d, issues)
	drv, err := registeredSQLiteDriver()
	require.NoError(t, err)
	capture := &pageConnector{dsn: "file:" + sqliteURIPath(d.Path()) + "?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)", driver: drv, queue: newWriteQueue()}
	original := d.DB
	d.DB = sql.OpenDB(capture)
	t.Cleanup(func() { require.NoError(t, original.Close()) })
	return d, &history, func(run func()) int {
		t.Helper()
		capture.fetches(t, true)
		run()
		return capture.fetches(t, false)
	}
}

// A change that touches links replays the history of the issues it names.
// Measured against a title edit, which replays one issue and no links, it must
// fetch about as many extra pages on a project with ten times the history:
// only the deeper indexes may add a few.
func TestFederationLinkChangePagesDoNotGrowWithHistory(t *testing.T) {
	type measured struct{ change, edit int }
	pushed := func(change func(*testing.T, *dbtest.FederationLinkHistory, int) db.RemoteEvent) func(*testing.T, int) measured {
		return func(t *testing.T, issues int) measured {
			t.Helper()
			d, history, fetches := linkCostHub(t, issues, dbtest.SeedFederationLinkHistory)
			push := func(event db.RemoteEvent) int {
				t.Helper()
				return fetches(func() {
					result, err := d.IngestFederationEvents(t.Context(), history.Push(event))
					require.NoError(t, err)
					require.Equal(t, 1, result.Accepted)
				})
			}
			// A push on a connection that has not read the schema yet pays
			// for reading it, so each kind runs once unmeasured and the lower
			// of two measured pushes counts.
			push(change(t, history, 0))
			push(history.EditEvent(t, history.Issues[63]))
			return measured{
				change: min(push(change(t, history, 1)), push(change(t, history, 2))),
				edit:   min(push(history.EditEvent(t, history.Issues[65])), push(history.EditEvent(t, history.Issues[67]))),
			}
		}
	}
	pulled := func(change func(*testing.T, *dbtest.FederationLinkHistory, int) db.RemoteEvent) func(*testing.T, int) measured {
		return func(t *testing.T, issues int) measured {
			t.Helper()
			d, history, fetches := linkCostHub(t, issues, dbtest.SeedFederationSpokeLinkHistory)
			pull := func(event db.RemoteEvent) int {
				t.Helper()
				project := history.Project
				if event.ProjectUID == history.Second.UID {
					project = history.Second
				}
				uids := []string{event.EventUID}
				return fetches(func() {
					inserted, err := d.InsertRemoteEvents(t.Context(), project.ID, []db.RemoteEvent{event})
					require.NoError(t, err)
					require.Equal(t, []bool{true}, inserted)
					require.NoError(t, d.MaterializeFederatedEvents(db.WithFederationPulledEventUIDs(t.Context(), uids), project.ID, uids))
				})
			}
			pull(change(t, history, 0))
			pull(history.EditEvent(t, history.Issues[63]))
			return measured{
				change: min(pull(change(t, history, 1)), pull(change(t, history, 2))),
				edit:   min(pull(history.EditEvent(t, history.Issues[65])), pull(history.EditEvent(t, history.Issues[67]))),
			}
		}
	}
	// Each call names a pair of issues no earlier call used.
	link := func(t *testing.T, history *dbtest.FederationLinkHistory, n int) db.RemoteEvent {
		return history.LinkEvent(t, history.Issues[21+20*n], history.Issues[32+20*n])
	}
	move := func(t *testing.T, history *dbtest.FederationLinkHistory, n int) db.RemoteEvent {
		return history.MoveEvent(t, history.Issues[21+20*n], history.Issues[32+20*n])
	}
	// A push to the seeded project also probes that project's moved issues,
	// whose number grows with the history. A title edit there pays the same, so
	// a link change is measured against it. A move is filed under the second
	// project, which holds no other move, so it is measured on its own.
	for _, c := range []struct {
		name        string
		measure     func(*testing.T, int) measured
		againstEdit bool
	}{
		{"pushed link", pushed(link), true},
		{"pushed move", pushed(move), false},
		{"pulled link", pulled(link), true},
		{"pulled move", pulled(move), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			small, large := c.measure(t, 150), c.measure(t, 1500)
			t.Logf("page fetches with 150 issues: change %d, edit %d; with 1500 issues: change %d, edit %d", small.change, small.edit, large.change, large.edit)
			// Deeper indexes add a page or two to each statement. Rereading the
			// group would add a page for every issue.
			growth, allowance := large.change-small.change, 60
			if c.againstEdit {
				growth -= large.edit - small.edit
			} else {
				// A move runs several times the statements of a link.
				allowance = small.change / 2
			}
			require.Less(t, growth, allowance, "the change must not read the history of issues it does not name")
		})
	}
}
