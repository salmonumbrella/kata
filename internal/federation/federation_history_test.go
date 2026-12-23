package federation

import (
	"encoding/json/v2"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
)

func TestFederationHistoryBackfill(t *testing.T) {
	ctx := t.Context()
	hub, projects := newMoveDeliveryHub(t, "history-project")
	p := projects[0]
	issue, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "early", Author: "worker"})
	require.NoError(t, err)
	_, _, err = hub.DB.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "worker", Body: "early comment"})
	require.NoError(t, err)
	_, closed, _, err := hub.DB.CloseIssueWithEvents(ctx, issue.ID, "done", "worker", "finished", []db.Evidence{{Type: "file", File: &db.FileEvidenceRef{Source: "docs", Path: "report.txt", Origin: hub.DB.InstanceUID(), Size: new(int64)}}})
	require.NoError(t, err)
	removed, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "removed", Author: "worker"})
	require.NoError(t, err)
	_, err = hub.DB.PurgeIssue(ctx, removed.ID, "worker", nil)
	require.NoError(t, err)
	baseline, err := hub.DB.FederationBindingByProject(ctx, p.ID)
	require.NoError(t, err)
	t.Run("wrong hub project UID", func(t *testing.T) {
		wrong := p
		wrong.UID = "01HZNQ7VFPK1XGD8R5MABCD4EA"
		spoke := newMoveDeliverySpoke(t, hub, []db.Project{wrong})
		s := spoke.env.DB
		id := spoke.projects[0].ID
		require.NoError(t, s.ResetFederatedProject(ctx, id, baseline.ReplayHorizonEventID, baseline.ReplayHorizonEventID-1))
		require.NoError(t, s.RequestFederationHistory(ctx, id))
		runner := Runner{DB: s}
		err := runner.backfillHistory(ctx, spoke.credentials, nil, make(map[int64]time.Time))
		require.ErrorContains(t, err, "hub project UID mismatch")
		h, err := s.FederationHistory(ctx, id)
		require.NoError(t, err)
		require.Zero(t, h.AfterID)
		require.NotEqual(t, "complete", h.State)
		require.Contains(t, h.LastError, "leave, then join under a new local project name without --hub-project-uid")
		require.Contains(t, h.LastError, wrong.UID)
		require.Contains(t, h.LastError, p.UID)
	})
	spoke := newMoveDeliverySpoke(t, hub, projects)
	s := spoke.env.DB
	id := spoke.projects[0].ID
	require.NoError(t, s.ResetFederatedProject(ctx, id, baseline.ReplayHorizonEventID, baseline.ReplayHorizonEventID-1))
	require.NoError(t, spoke.sync(t, 0))
	before, err := s.FederationBindingByProject(ctx, id)
	require.NoError(t, err)
	q := db.EventsAfterParams{Backfilled: true, IssueUID: issue.UID, Limit: 10}
	events, err := s.EventsAfter(ctx, q)
	require.NoError(t, err)
	require.Empty(t, events)
	local, err := s.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	_, _, err = hub.DB.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "worker", Body: "late comment"})
	require.NoError(t, err)
	require.NoError(t, s.RequestFederationHistory(ctx, id))
	runner := Runner{DB: s}
	require.Error(t, runner.backfillHistory(ctx, newMoveCredentialStore(), nil, make(map[int64]time.Time)))
	h, err := s.FederationHistory(ctx, id)
	require.NoError(t, err)
	require.NotEmpty(t, h.LastError)
	require.NoError(t, runner.backfillHistory(ctx, spoke.credentials, nil, make(map[int64]time.Time)))
	events, err = s.EventsAfter(ctx, q)
	require.NoError(t, err)
	require.NotEmpty(t, events)
	require.Equal(t, "issue.created", events[0].Type)
	require.Len(t, events, 3)
	unchanged, err := s.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, local, unchanged)
	raw := spoke.env.RequireOK(t, fmt.Sprintf("/api/v1/projects/%d/events?issue=%s&backfilled=true&include_effective_close_event_uid=true", id, issue.UID))
	var body api.PollEventsBody
	require.NoError(t, json.Unmarshal(raw, &body))
	require.Equal(t, closed[0].UID, body.EffectiveCloseEventUID)
	after, err := s.FederationBindingByProject(ctx, id)
	require.NoError(t, err)
	require.Equal(t, before, after)
	h, err = s.FederationHistory(ctx, id)
	require.NoError(t, err)
	require.Equal(t, "complete", h.State)
	require.Empty(t, h.LastError)
	t.Run("legacy", func(t *testing.T) {
		raw := spoke.env.RequireOK(t, fmt.Sprintf("/api/v1/projects/%d/events?issue=%s&include_effective_close_event_uid=true", id, issue.UID))
		var live api.PollEventsBody
		require.NoError(t, json.Unmarshal(raw, &live))
		require.Empty(t, live.EffectiveCloseEventUID)
	})
	t.Run("audit", func(t *testing.T) {
		path := fmt.Sprintf("/api/v1/audit/closes?project_id=%d", id)
		require.JSONEq(t, `{"rows":[]}`, string(spoke.env.RequireOK(t, path)))
		var audit api.AuditClosesResponse
		require.NoError(t, json.Unmarshal(spoke.env.RequireOK(t, path+"&backfilled=true"), &audit.Body))
		require.Len(t, audit.Body.Rows, 1)
		require.Equal(t, closed[0].UID, audit.Body.Rows[0].EventUID)
		require.Contains(t, audit.Body.Rows[0].Message, "finished")
	})
	for _, suffix := range []string{"", "&event_uid=" + closed[0].UID} {
		t.Run("file"+suffix, func(t *testing.T) {
			require.Contains(t, string(spoke.env.RequireOK(t, fmt.Sprintf("/api/v1/projects/%d/issues/%s/file-evidence?index=0%s", id, issue.UID, suffix))), "report.txt")
		})
	}
	_, err = s.LeaveFederationReplica(ctx, id)
	require.NoError(t, err)
	_, err = s.UpsertFederationBinding(ctx, before)
	require.NoError(t, err)
	require.NoError(t, s.RequestFederationHistory(ctx, id))
	require.Error(t, runner.backfillHistory(ctx, newMoveCredentialStore(), nil, make(map[int64]time.Time)))
	t.Run("rejoin", func(t *testing.T) {
		rows, err := s.EventsAfter(ctx, q)
		require.NoError(t, err)
		require.Len(t, rows, 3)
	})
	_, err = s.LeaveFederationReplica(ctx, id)
	require.NoError(t, err)
	target, err := s.CreateProject(ctx, "merged")
	require.NoError(t, err)
	_, err = s.MergeProjects(ctx, db.MergeProjectsParams{SourceProjectID: id, TargetProjectID: target.ID, Actor: "worker"})
	require.NoError(t, err)
	rows, err := s.EventsAfter(ctx, q)
	require.NoError(t, err)
	require.Len(t, rows, 3)
	require.Equal(t, target.Name, rows[0].ProjectName)
}

func TestFederationHistoryBackfillResumesBetweenSyncs(t *testing.T) {
	ctx := t.Context()
	hub, projects := newMoveDeliveryHub(t, "source", "destination")
	p := projects[1]
	moved, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: projects[0].ID, Title: "moved", Author: "worker"})
	require.NoError(t, err)
	_, err = hub.DB.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: moved.ID, FromProjectID: projects[0].ID, ToProjectID: p.ID, IfMatchRev: moved.Revision, Actor: "worker"})
	require.NoError(t, err)
	issue, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "early", Author: "worker"})
	require.NoError(t, err)
	const pageSize = 10
	for i := range pageSize {
		_, _, err = hub.DB.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "worker", Body: fmt.Sprint(i)})
		require.NoError(t, err)
	}
	last, err := hub.DB.MaxEventID(ctx)
	require.NoError(t, err)
	spoke := newMoveDeliverySpoke(t, hub, projects)
	bad := spoke.projects[0]
	require.NoError(t, spoke.credentials.DeleteFederationCredential(ctx, bad.UID))
	require.NoError(t, spoke.env.DB.ResetFederatedProject(ctx, bad.ID, last+1, last))
	require.NoError(t, spoke.env.DB.RequestFederationHistory(ctx, bad.ID))
	s := spoke.env.DB
	id := spoke.projects[1].ID
	require.NoError(t, s.ResetFederatedProject(ctx, id, last+1, last))
	require.NoError(t, s.RequestFederationHistory(ctx, id))
	now := time.Now()
	r := Runner{DB: s, historyPageSize: pageSize, refusalClock: func() time.Time { return now }, Interval: time.Minute}
	retry := make(map[int64]time.Time)
	require.Error(t, r.backfillHistory(ctx, spoke.credentials, nil, retry))
	h, err := s.FederationHistory(ctx, id)
	require.NoError(t, err)
	require.Equal(t, "backfilling", h.State)
	require.Positive(t, h.AfterID)
	push, _, err := s.CreateIssue(ctx, db.CreateIssueParams{ProjectID: id, Title: "push", Author: "worker"})
	require.NoError(t, err)
	pull, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "pull", Author: "worker"})
	require.NoError(t, err)
	require.NoError(t, spoke.sync(t, 1))
	_, err = hub.DB.IssueByUID(ctx, push.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	_, err = s.IssueByUID(ctx, pull.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.NoError(t, r.backfillHistory(ctx, spoke.credentials, nil, retry))
	h, err = s.FederationHistory(ctx, id)
	require.NoError(t, err)
	require.Equal(t, "complete", h.State)
	now = now.Add(time.Minute)
	require.ErrorContains(t, r.backfillHistory(ctx, spoke.credentials, nil, retry), "missing federation credential")
	n, err := s.FederationHistoryCount(ctx, issue.UID)
	require.NoError(t, err)
	require.EqualValues(t, pageSize+1, n)
	rows, err := s.EventsAfter(ctx, db.EventsAfterParams{Backfilled: true, IssueUID: moved.UID, Limit: 10})
	require.NoError(t, err)
	for _, row := range rows {
		if row.Type == "issue.created" {
			require.Equal(t, bad.ID, row.ProjectID)
			return
		}
	}
	t.Fatal("missing moved-in creation")
}
