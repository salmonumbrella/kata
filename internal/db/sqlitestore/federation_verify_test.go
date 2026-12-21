package sqlitestore

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
)

func TestVerifyFederationRepairIsExplicitAndIdempotent(t *testing.T) {
	ctx := t.Context()
	store, project, issue := incrementalTestStore(t)
	allow := func(context.Context, int64) error { return nil }
	_, err := store.ExecContext(ctx, "UPDATE issues SET title='drift' WHERE id=?", issue.ID)
	require.NoError(t, err)
	check, err := store.VerifyFederation(ctx, project.ID, false, false, allow)
	require.NoError(t, err)
	require.Contains(t, check.Drift, "issues")
	require.False(t, check.Repaired)
	before, err := store.IssueByID(ctx, issue.ID)
	require.NoError(t, err)
	require.Equal(t, "drift", before.Title)

	ctx, capture := db.WithFederationMoveResetCapture(ctx)
	fixed, err := store.VerifyFederation(ctx, project.ID, false, true, allow)
	require.NoError(t, err)
	require.True(t, fixed.Repaired)
	cursor, err := store.attributionUIResetAfter(ctx, 0, project.ID)
	require.NoError(t, err)
	require.Positive(t, cursor)
	require.Equal(t, []db.FederationProjectReset{{ProjectID: project.ID, EventID: cursor}}, capture.Resets)
	after, err := store.IssueByID(ctx, issue.ID)
	require.NoError(t, err)
	require.Equal(t, issue.Title, after.Title)
	again, err := store.VerifyFederation(ctx, project.ID, false, true, allow)
	require.NoError(t, err)
	require.Empty(t, again.Drift)
	require.False(t, again.Repaired)
	current, err := store.IssueByID(ctx, issue.ID)
	require.NoError(t, err)
	require.Equal(t, after, current)
	require.Equal(t, []db.FederationProjectReset{{ProjectID: project.ID, EventID: cursor}}, capture.Resets)
}

// The request fence runs only on entry to the writer. Make the original
// comparison stale at that boundary without scheduling a race between goroutines.
func TestVerifyFederationRechecksDriftInsideFence(t *testing.T) {
	ctx := t.Context()
	store, project, issue := incrementalTestStore(t)
	require.NoError(t, store.MaterializeFederatedProject(ctx, project.ID))
	_, err := store.ExecContext(ctx, "UPDATE issues SET title='drift' WHERE id=?", issue.ID)
	require.NoError(t, err)
	fences := 0
	ctx = db.WithTransactionFence(ctx, func(ctx context.Context, tx db.Transaction) error {
		fences++
		_, err := tx.ExecContext(ctx, "UPDATE issues SET title=? WHERE id=?", issue.Title, issue.ID)
		return err
	})
	allow := func(context.Context, int64) error { return nil }
	check, err := store.VerifyFederation(ctx, project.ID, false, false, allow)
	require.NoError(t, err)
	require.Contains(t, check.Drift, "issues")
	require.Zero(t, fences)
	check, err = store.VerifyFederation(ctx, project.ID, false, true, allow)
	require.NoError(t, err)
	require.Empty(t, check.Drift)
	require.False(t, check.Repaired)
	require.Equal(t, 1, fences)
	_, err = store.VerifyFederation(ctx, project.ID, false, true, allow)
	require.NoError(t, err)
	require.Equal(t, 1, fences, "clean repair must skip the writer")
}

func TestVerifyFederationRepairsReplyOnlyDrift(t *testing.T) {
	ctx := t.Context()
	store, project, issue := incrementalTestStore(t)
	parent, _, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "worker", Body: "Question"})
	require.NoError(t, err)
	reply, _, err := store.CreateComment(ctx, db.CreateCommentParams{
		IssueID: issue.ID, Author: "worker", Body: "Answer", ReplyToUID: parent.UID, ReplyKind: "reply",
	})
	require.NoError(t, err)
	require.NoError(t, store.MaterializeFederatedProject(ctx, project.ID))
	allow := func(context.Context, int64) error { return nil }
	for _, prepared := range []bool{false, true} {
		_, err := store.ExecContext(ctx, "UPDATE comments SET reply_to_uid=NULL, reply_kind=NULL WHERE uid=?", reply.UID)
		require.NoError(t, err)
		check, err := store.VerifyFederation(ctx, project.ID, false, false, allow)
		require.NoError(t, err)
		require.Equal(t, []string{"comments"}, check.Drift)
		if prepared {
			require.NoError(t, store.MaterializeFederatedProject(ctx, project.ID))
		} else {
			fixed, err := store.VerifyFederation(ctx, project.ID, false, true, allow)
			require.NoError(t, err)
			require.True(t, fixed.Repaired)
		}
		var target, kind string
		require.NoError(t, store.QueryRowContext(ctx, "SELECT reply_to_uid,reply_kind FROM comments WHERE uid=?", reply.UID).Scan(&target, &kind))
		require.Equal(t, parent.UID, target)
		require.Equal(t, "reply", kind)
	}
}

func TestVerifyFederationRepairLeavesUnverifiedCronRowsAlone(t *testing.T) {
	ctx := t.Context()
	store, project, issue := incrementalTestStore(t)
	job, _, err := store.PutCronJob(ctx, db.PutCronJob{
		ProjectID: project.ID, Name: "Review", Actor: "worker",
		Definition: cron.JobDefinition{
			Version: 1, Kind: "job", Trigger: cron.Trigger{Kind: "manual"},
			Action:  cron.Action{Kind: "execute", Prompt: "Review"},
			Issue:   &cron.IssuePolicy{Kind: "per-run", Title: "Review"},
			Overlap: "forbid", Catchup: "skip",
		},
	})
	require.NoError(t, err)
	_, err = store.ExecContext(ctx, "DELETE FROM cron_jobs WHERE uid=?", job.UID)
	require.NoError(t, err)
	_, err = store.ExecContext(ctx, "UPDATE issues SET title='drift' WHERE id=?", issue.ID)
	require.NoError(t, err)
	allow := func(context.Context, int64) error { return nil }
	report, err := store.VerifyFederation(ctx, project.ID, false, true, allow)
	require.NoError(t, err)
	require.True(t, report.Repaired)
	require.Equal(t, []string{"issues"}, report.Drift)
	_, err = store.CronJob(ctx, project.ID, job.UID)
	require.ErrorIs(t, err, db.ErrNotFound)
	require.NoError(t, store.MaterializeFederatedProject(ctx, project.ID))
	_, err = store.CronJob(ctx, project.ID, job.UID)
	require.NoError(t, err, "ordinary full replay still restores the retained job")
}

func TestVerifyFederationRebuildsCorruptDerivedRows(t *testing.T) {
	ctx := t.Context()
	s, p, issue := incrementalTestStore(t)
	peer, _, err := s.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "peer", Author: "worker"})
	require.NoError(t, err)
	_, ev, err := s.CreateLinkAndEvent(ctx, db.CreateLinkParams{
		FromIssueID: issue.ID, ToIssueID: peer.ID, Type: "blocks", Author: "worker",
	}, db.LinkEventParams{
		EventType: "issue.linked", EventIssueID: issue.ID, Actor: "worker",
		FromUID: issue.UID, FromShortID: issue.ShortID, ToUID: peer.UID, ToShortID: peer.ShortID,
	})
	require.NoError(t, err)
	allow := func(context.Context, int64) error { return nil }
	cold, err := s.VerifyFederation(ctx, p.ID, false, true, allow)
	require.NoError(t, err)
	require.Empty(t, cold.Drift, "a local write retires coverage and its winner")
	require.False(t, cold.Repaired)
	require.NoError(t, s.MaterializeFederatedProject(ctx, p.ID))
	_, err = s.ExecContext(ctx, "INSERT INTO federation_link_gaps(event_uid,project_id) VALUES(?,?)", ev.UID, p.ID)
	require.NoError(t, err)
	_, err = s.ExecContext(ctx, "INSERT INTO federation_link_arrivals(project_id,issue_uid) VALUES(?,?)", p.ID, issue.UID)
	require.NoError(t, err)
	pending, err := s.VerifyFederation(ctx, p.ID, false, false, allow)
	require.NoError(t, err)
	require.Empty(t, pending.Drift)
	require.NoError(t, s.MaterializeFederatedProject(ctx, p.ID))
	_, err = s.ExecContext(ctx, "UPDATE federation_link_operations SET operations='[]' WHERE event_uid=$1", ev.UID)
	require.NoError(t, err)
	_, err = s.ExecContext(ctx, "UPDATE federation_link_candidates SET type='parent' WHERE event_uid=$1", ev.UID)
	require.NoError(t, err)
	_, err = s.ExecContext(ctx, "UPDATE federation_link_state SET pending_from=1 WHERE event_uid=$1", ev.UID)
	require.NoError(t, err)
	_, err = s.ExecContext(ctx, "UPDATE federation_link_coverage SET has_moves=1 WHERE project_id=$1", p.ID)
	require.NoError(t, err)
	_, err = s.ExecContext(ctx, `INSERT INTO federation_issue_folds(issue_uid,covered_id,state)
 VALUES($1,-1,'invalid') ON CONFLICT(issue_uid) DO UPDATE SET covered_id=-1,state='invalid'`, issue.UID)
	require.NoError(t, err)
	report, err := s.VerifyFederation(ctx, p.ID, false, false, allow)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"federation_link_operations", "federation_link_candidates", "federation_link_state", "federation_link_coverage", "federation_issue_folds"}, report.Drift)
	require.False(t, report.Repaired)
	fixed, err := s.VerifyFederation(ctx, p.ID, false, true, allow)
	require.NoError(t, err)
	require.Equal(t, report.Drift, fixed.Drift)
	require.True(t, fixed.Repaired)
	again, err := s.VerifyFederation(ctx, p.ID, false, true, allow)
	require.NoError(t, err)
	require.False(t, again.Repaired)
	require.Empty(t, again.Drift)
}

func TestVerifyFederationAllowsValidCheckpointBehindJournal(t *testing.T) {
	ctx := t.Context()
	store, project, issue := incrementalTestStore(t)
	put := func(clock int64, payload string) string {
		e := incrementalRemoteEvent(t, project, issue.UID, "issue.updated", payload, clock)
		inserted, err := store.InsertRemoteEvent(ctx, project.ID, e)
		require.NoError(t, err)
		require.True(t, inserted)
		return e.EventUID
	}
	first := put(9_000_000_000_000, `{"title":"checkpoint"}`)
	require.NoError(t, store.MaterializeFederatedEvents(ctx, project.ID, []string{first}))
	var covered int64
	require.NoError(t, store.QueryRowContext(ctx, "SELECT covered_id FROM federation_issue_folds WHERE issue_uid=?", issue.UID).Scan(&covered))
	put(9_000_000_000_001, `{"title":"newer"}`)
	allow := func(context.Context, int64) error { return nil }
	check, err := store.VerifyFederation(ctx, project.ID, false, false, allow)
	require.NoError(t, err)
	require.Contains(t, check.Drift, "issues")
	require.NotContains(t, check.Drift, "federation_issue_folds")
	_, err = store.ExecContext(ctx, "UPDATE federation_issue_folds SET state='{}' WHERE covered_id=?", covered)
	require.NoError(t, err)
	check, err = store.VerifyFederation(ctx, project.ID, false, true, allow)
	require.NoError(t, err)
	require.Contains(t, check.Drift, "federation_issue_folds")
	require.True(t, check.Repaired)
	var count int
	require.NoError(t, store.QueryRowContext(ctx, "SELECT COUNT(*) FROM federation_issue_folds WHERE issue_uid=? AND state='{}'", issue.UID).Scan(&count))
	require.Zero(t, count)
}

func TestVerifyFederationSingleProjectFoldsSiblingParent(t *testing.T) {
	ctx := t.Context()
	s, p, child := incrementalTestStore(t)
	other, err := s.CreateProject(ctx, "other-project")
	require.NoError(t, err)
	_, err = s.EnableProjectFederation(ctx, other.ID, "tester")
	require.NoError(t, err)
	local, _, err := s.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "old parent", Author: "tester"})
	require.NoError(t, err)
	next, _, err := s.CreateIssue(ctx, db.CreateIssueParams{ProjectID: other.ID, Title: "new parent", Author: "tester"})
	require.NoError(t, err)
	for i, parent := range []db.Issue{local, next} {
		project := []db.Project{p, other}[i]
		payload := fmt.Sprintf(`{"from_uid":%q,"to_uid":%q,"type":"parent"}`, child.UID, parent.UID)
		event := incrementalRemoteEvent(t, project, child.UID, "issue.linked", payload, 9_000_000_000_000+int64(i))
		_, err = s.InsertRemoteEvent(ctx, project.ID, event)
		require.NoError(t, err)
	}
	require.NoError(t, s.MaterializeFederatedProject(ctx, p.ID))
	denied := errors.New("sibling denied")
	_, err = s.VerifyFederation(ctx, p.ID, false, false, func(_ context.Context, id int64) error {
		if id == other.ID {
			return denied
		}
		return nil
	})
	require.ErrorIs(t, err, denied)
	check, err := s.VerifyFederation(ctx, p.ID, false, false, func(context.Context, int64) error { return nil })
	require.NoError(t, err)
	require.Equal(t, []string{p.Name}, check.Projects)
	require.Empty(t, check.Drift)
}

func TestVerifyFederationColdMoveRequiresDeclaredSource(t *testing.T) {
	ctx, capture := db.WithFederationMoveResetCapture(t.Context())
	s, dest, _ := incrementalTestStore(t)
	_, err := s.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: dest.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
		HubProjectID: dest.ID, HubProjectUID: dest.UID, Enabled: true, PushEnabled: true, Actor: "tester",
	})
	require.NoError(t, err)
	source, err := s.CreateProject(ctx, "detached-project")
	require.NoError(t, err)
	uid := mustNewUID(t)
	short := strings.ToLower(uid[len(uid)-4:])
	snapshot := fmt.Sprintf(`{"uid":%q,"short_id":%q,"title":"cold move","body":"","author":"tester","status":"open","metadata":{},"created_at":"2026-05-23T11:00:00.000Z"}`, uid, short)
	payload := moveEventPayload(t, db.Issue{UID: uid, ShortID: short}, source, dest, short, snapshot)
	event := incrementalRemoteEvent(t, dest, uid, "issue.moved", payload, 9_000_000_000_000)
	_, err = s.InsertRemoteEvent(ctx, dest.ID, event)
	require.NoError(t, err)
	for _, group := range []bool{false, true} {
		_, err = s.VerifyFederation(ctx, dest.ID, group, true, func(context.Context, int64) error { return nil })
		require.ErrorIs(t, err, db.ErrFederationRepairRequiresGroup)
	}
	require.Empty(t, capture.Resets)
	var count int
	require.NoError(t, s.QueryRowContext(ctx, "SELECT count(*) FROM events WHERE project_id=? AND type=?", source.ID, db.ProjectScopeResetEventType).Scan(&count))
	require.Zero(t, count)
}

// BenchmarkVerifyFederation measures clean verification and full replay.
func BenchmarkVerifyFederation(b *testing.B) {
	dbtest.BenchmarkVerifyFederation(b, issueFoldFixture, federationFoldEvents)
}
