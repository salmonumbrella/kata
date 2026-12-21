package pgstore

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/uid"
)

func TestFederationParentHistoryCoverage(t *testing.T) {
	fixture := newFederationGroupFixture(t)
	child := fixture.seedIssue(t, fixture.first, 1)
	peer := fixture.seedIssue(t, fixture.second, 2)
	projects := []int64{fixture.first.ID, fixture.second.ID}
	ctx := t.Context()
	tx, err := fixture.store.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, tx.Rollback()) }()
	scope := db.FederationLinkScope{{FromUID: child, Type: "parent"}: {}}
	_, complete, err := federationLinkHistory(ctx, tx, projects, scope)
	require.NoError(t, err)
	require.False(t, complete, "a standalone remote page is not a reconciled projection")
	require.NoError(t, db.BackfillFederationLinkIndex(ctx, tx, projects))
	history, complete, err := federationLinkHistory(ctx, tx, projects, scope)
	require.NoError(t, err)
	require.True(t, complete)
	require.Empty(t, history)

	// An unlink with no related header can encode its child using JSON escapes.
	id, err := uid.New()
	require.NoError(t, err)
	escaped := fmt.Sprintf(`\u%04x%s`, child[0], child[1:])
	payload := fmt.Sprintf(`{"type":"parent","from_uid":"%s","to_uid":"%s","link_from_uid":"%s","link_to_uid":"%s"}`, peer, escaped, escaped, peer)
	_, err = tx.ExecContext(ctx, `INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash)
        VALUES($1,$2,$3,$4,$5,'issue.unlinked','tester',$6,3,0,$7)`, id, fixture.origin, fixture.second.ID, fixture.second.Name, peer, payload, strings.Repeat("a", 64))
	require.NoError(t, err)
	_, complete, err = federationLinkHistory(ctx, tx, projects, scope)
	require.NoError(t, err)
	require.False(t, complete)
	require.NoError(t, db.BackfillFederationLinkIndex(ctx, tx, projects))
	history, complete, err = federationLinkHistory(ctx, tx, projects, scope)
	require.NoError(t, err)
	require.True(t, complete)
	require.Len(t, history, 1)
	require.Equal(t, id, history[0].State.Clock.EventUID)
	_, err = tx.ExecContext(ctx, `DELETE FROM federation_link_candidates WHERE event_uid=$1`, id)
	require.NoError(t, err)
	_, complete, err = federationLinkHistory(ctx, tx, projects, scope)
	require.NoError(t, err)
	require.False(t, complete)
}
