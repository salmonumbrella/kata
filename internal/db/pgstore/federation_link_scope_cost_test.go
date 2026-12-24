package pgstore

import (
	"encoding/json/v2"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest/federationtest"
)

// A link push replays the history of the two issues it links. Measured
// against a title edit, which replays one issue and no links, its reads must
// touch about as many extra blocks on a project with ten times the history:
// only the deeper indexes may add a few.
func TestFederationLinkPushBlocksDoNotGrowWithHistory(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres")
	}
	ParallelTestSlot(t)
	ctx := t.Context()
	measure := func(issues int) (link, edit int) {
		t.Helper()
		dsn, cleanup := defaultSchemaTemplate.NewDatabase(t, ctx)
		t.Cleanup(cleanup)
		d, err := Open(ctx, dsn)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, d.Close()) })
		history := federationtest.SeedFederationLinkHistory(t, d, issues)
		_, err = d.ExecContext(ctx, "ANALYZE")
		require.NoError(t, err)
		recorder := AttachQueryRecorderForTest(t, d, dsn, Config{Schema: "kata"})
		// blocks replays the reads a push ran and totals the blocks they touch.
		blocks := func(p db.FederationIngestParams) int {
			t.Helper()
			before := len(recorder.Queries())
			result, err := d.IngestFederationEvents(recorder.Context(ctx), p)
			require.NoError(t, err)
			require.Equal(t, 1, result.Accepted)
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
		link = blocks(history.LinkPush(t, history.Issues[41], history.Issues[52]))
		edit = blocks(history.EditPush(t, history.Issues[63]))
		return link, edit
	}
	smallLink, smallEdit := measure(150)
	largeLink, largeEdit := measure(1500)
	t.Logf("blocks read with 150 issues: link %d, edit %d; with 1500 issues: link %d, edit %d", smallLink, smallEdit, largeLink, largeEdit)
	require.Positive(t, smallLink-smallEdit)
	require.Less(t, largeLink-largeEdit, smallLink-smallEdit+60, "a link push must not read the history of issues it does not link")
}
