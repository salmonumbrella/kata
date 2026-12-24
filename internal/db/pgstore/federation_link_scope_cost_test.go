package pgstore

import (
	"encoding/json/v2"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
)

// A change that touches links replays the history of the issues it names.
// Measured against a title edit, which replays one issue and no links, its
// reads must touch about as many extra blocks on a project with ten times the
// history: only the deeper indexes may add a few.
func TestFederationLinkChangeBlocksDoNotGrowWithHistory(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres")
	}
	ParallelTestSlot(t)
	ctx := t.Context()
	type measured struct{ change, edit int }
	measure := func(t *testing.T, issues int, spoke, move bool) measured {
		t.Helper()
		dsn, cleanup := defaultSchemaTemplate.NewDatabase(t, ctx)
		t.Cleanup(cleanup)
		d, err := Open(ctx, dsn)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, d.Close()) })
		seed := dbtest.SeedFederationLinkHistory
		if spoke {
			seed = dbtest.SeedFederationSpokeLinkHistory
		}
		history := seed(t, d, issues)
		_, err = d.ExecContext(ctx, "ANALYZE")
		require.NoError(t, err)
		recorder := AttachQueryRecorderForTest(t, d, dsn, Config{Schema: "kata"})
		// blocks replays the reads a change ran and totals the blocks they touch.
		blocks := func(event db.RemoteEvent) int {
			t.Helper()
			before := len(recorder.Queries())
			if spoke {
				project := history.Project
				if event.ProjectUID == history.Second.UID {
					project = history.Second
				}
				uids := []string{event.EventUID}
				inserted, err := d.InsertRemoteEvents(recorder.Context(ctx), project.ID, []db.RemoteEvent{event})
				require.NoError(t, err)
				require.Equal(t, []bool{true}, inserted)
				require.NoError(t, d.MaterializeFederatedEvents(db.WithFederationPulledEventUIDs(recorder.Context(ctx), uids), project.ID, uids))
			} else {
				result, err := d.IngestFederationEvents(recorder.Context(ctx), history.Push(event))
				require.NoError(t, err)
				require.Equal(t, 1, result.Accepted)
			}
			total := 0
			for _, q := range recorder.Queries()[before:] {
				statement := strings.ToUpper(strings.TrimSpace(q.SQL))
				if !strings.HasPrefix(statement, "SELECT") && !strings.HasPrefix(statement, "WITH") {
					continue
				}
				if strings.Contains(statement, "FOR UPDATE") || strings.Contains(statement, "FOR SHARE") || strings.Contains(statement, "PG_ADVISORY") {
					continue
				}
				var raw []byte
				require.NoError(t, d.QueryRowContext(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+q.SQL, q.Args...).Scan(&raw), q.SQL)
				var plans []struct {
					Plan struct {
						Hits  int `json:"Shared Hit Blocks"`
						Reads int `json:"Shared Read Blocks"`
					}
				}
				require.NoError(t, json.Unmarshal(raw, &plans))
				require.Len(t, plans, 1)
				total += plans[0].Plan.Hits + plans[0].Plan.Reads
			}
			return total
		}
		change := history.LinkEvent(t, history.Issues[41], history.Issues[52])
		if move {
			change = history.MoveEvent(t, history.Issues[41], history.Issues[52])
		}
		return measured{blocks(change), blocks(history.EditEvent(t, history.Issues[63]))}
	}
	// A push to the seeded project also probes that project's moved issues,
	// whose number grows with the history. A title edit there pays the same, so
	// a link change is measured against it. A move is filed under the second
	// project, which holds no other move, so it is measured on its own.
	for _, c := range []struct {
		name        string
		spoke, move bool
	}{
		{"pushed link", false, false},
		{"pushed move", false, true},
		{"pulled link", true, false},
		{"pulled move", true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			small, large := measure(t, 150, c.spoke, c.move), measure(t, 1500, c.spoke, c.move)
			t.Logf("blocks read with 150 issues: change %d, edit %d; with 1500 issues: change %d, edit %d", small.change, small.edit, large.change, large.edit)
			require.Positive(t, small.change-small.edit)
			// Deeper indexes add a block or two to each statement. Rereading the
			// group would add a block for every issue.
			growth, allowance := large.change-small.change, 60
			if c.move {
				// A move runs several times the statements of a link.
				allowance = small.change / 2
			} else {
				growth -= large.edit - small.edit
			}
			require.Less(t, growth, allowance, "the change must not read the history of issues it does not name")
		})
	}
}
