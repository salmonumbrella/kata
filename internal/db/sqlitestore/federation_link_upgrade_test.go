package sqlitestore

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestFederationLinkUpgrade62(t *testing.T) {
	ctx := t.Context()
	file := filepath.Join(t.TempDir(), "upgrade.db")
	store, err := Open(ctx, file)
	require.NoError(t, err)
	_, err = store.ExecContext(ctx, DropLinkIndexForTest+`DROP TABLE federation_link_state; DROP TABLE federation_link_operations; UPDATE meta SET value='62' WHERE key='schema_version'`)
	require.NoError(t, err)
	require.NoError(t, store.Close())
	require.NoError(t, UpgradeInPlace(ctx, file))
	reopened, err := Open(ctx, file)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	_, err = reopened.ExecContext(ctx, `SELECT event_uid FROM federation_link_operations UNION ALL SELECT event_uid FROM federation_link_state`)
	require.NoError(t, err)
}

const dropIssueFoldForTest = `
 DROP TRIGGER trg_events_invalidate_fold_insert;
 DROP TRIGGER trg_events_invalidate_fold_delete;
 DROP TRIGGER trg_events_invalidate_fold_update;
 DROP TABLE federation_issue_folds;
`

// DropLinkIndexForTest strips the version 64 and 65 objects from older upgrade fixtures.
const DropLinkIndexForTest = dropIssueFoldForTest + `
 DROP TRIGGER trg_link_source_insert;
 DROP TRIGGER trg_link_relocation_insert;
 DROP TRIGGER trg_link_source_update;
 DROP TRIGGER trg_link_source_delete;
 DROP INDEX idx_link_pending_from;
 DROP INDEX idx_link_pending_to;
 DROP TRIGGER trg_link_operation_delete;
 DROP TRIGGER trg_link_operation_update;
 DROP TRIGGER trg_link_endpoint_insert;
 DROP TRIGGER trg_link_endpoint_update;
 DROP TRIGGER trg_link_endpoint_delete;
 DROP TRIGGER trg_link_binding_insert;
 DROP TRIGGER trg_link_binding_update;
 DROP TRIGGER trg_link_binding_delete;
 DROP TRIGGER trg_link_archive;
 DROP TRIGGER trg_link_root_removed;
 DROP TRIGGER trg_link_receipt_removed;
 DROP INDEX idx_events_project_author_rewrite;
 DROP INDEX idx_link_relocations;
 DROP TABLE federation_link_arrivals;
 DROP TABLE federation_link_candidates;
 DROP TABLE federation_link_gaps;
 DROP TABLE federation_link_coverage;
`

func TestFederationLinkUpgrade63(t *testing.T) {
	ctx := t.Context()
	file := filepath.Join(t.TempDir(), "upgrade.db")
	store, err := Open(ctx, file)
	require.NoError(t, err)
	project, err := store.CreateProject(ctx, "hub-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "work", Author: "tester"})
	require.NoError(t, err)
	_, err = store.EnableProjectFederation(ctx, project.ID, "tester")
	require.NoError(t, err)
	peer, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "parent", Author: "worker"})
	require.NoError(t, err)
	_, _, err = store.CreateLinkAndEvent(ctx, db.CreateLinkParams{FromIssueID: issue.ID, ToIssueID: peer.ID, Type: "parent", Author: "worker"}, db.LinkEventParams{EventType: "issue.linked", EventIssueID: issue.ID, FromUID: issue.UID, ToUID: peer.UID, Actor: "worker"})
	require.NoError(t, err)
	_, err = store.ExecContext(ctx, DropLinkIndexForTest+`UPDATE meta SET value='63' WHERE key='schema_version'`)
	require.NoError(t, err)
	require.NoError(t, store.Close())
	require.NoError(t, UpgradeInPlace(ctx, file))
	reopened, err := Open(ctx, file)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	check := func(want bool) {
		tx, err := reopened.BeginTx(ctx, nil)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		scope := db.FederationLinkScope{{FromUID: issue.UID, Type: "parent"}: {}}
		events, complete, err := federationLinkHistory(ctx, tx, []int64{project.ID}, scope)
		require.NoError(t, err)
		require.Equal(t, want, complete)
		if want {
			require.Len(t, events, 1)
		}
	}
	check(false)
	require.NoError(t, reopened.MaterializeFederatedProject(ctx, project.ID))
	check(true)
}
