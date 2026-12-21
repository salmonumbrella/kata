package sqlitestore

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestFederationParentHistoryCoverage(t *testing.T) {
	store, project, issue := incrementalTestStore(t)
	ctx := t.Context()
	peer, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "peer", Author: "tester"})
	require.NoError(t, err)
	tx, err := store.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, tx.Rollback()) }()
	event := incrementalRemoteEvent(t, project, issue.UID, "issue.links_changed", `{"issue_uid":"`+issue.UID+`","parent_set_uid":"`+peer.UID+`"}`, 9_000_000_000_000)
	batch := []preparedFederationIngestEvent{{Event: event}}
	m, err := prepareFederationMaterializationTx(ctx, tx, project.ID, batch)
	require.NoError(t, err)
	require.True(t, m.linkScope.Contains(db.FoldLinkKey{FromUID: issue.UID, Type: "parent"}))
	require.True(t, m.links.Links[db.FoldLinkKey{FromUID: issue.UID, ToUID: peer.UID, Type: "parent"}].Present)

	// A sibling document can name this child without either header.
	_, err = tx.ExecContext(ctx, `INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash)
        VALUES(?,?,?,?,?,'issue.snapshot','tester',?,1,0,?)`, event.EventUID, store.InstanceUID(), project.ID, project.Name, peer.UID,
		`{"links":[{"incoming":true,"type":"parent","to_issue_uid":"`+issue.UID+`"}]}`, event.ContentHash)
	require.NoError(t, err)
	projects := []int64{project.ID}
	_, complete, err := federationLinkHistory(ctx, tx, projects, m.linkScope)
	require.NoError(t, err)
	require.False(t, complete)
	require.NoError(t, db.BackfillFederationLinkIndex(ctx, tx, projects))
	history, complete, err := federationLinkHistory(ctx, tx, projects, m.linkScope)
	require.NoError(t, err)
	require.True(t, complete)
	require.Len(t, history, 1)
	require.Equal(t, event.EventUID, history[0].State.Clock.EventUID)
	_, err = tx.ExecContext(ctx, `DELETE FROM federation_link_candidates WHERE event_uid=$1`, event.EventUID)
	require.NoError(t, err)
	_, complete, err = federationLinkHistory(ctx, tx, projects, m.linkScope)
	require.NoError(t, err)
	require.False(t, complete)
}
