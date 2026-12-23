package federation

import (
	"encoding/json/v2"
	"fmt"
	"testing"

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
	_, closed, _, err := hub.DB.CloseIssueWithEvents(ctx, issue.ID, "done", "worker", "finished", nil)
	require.NoError(t, err)
	removed, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "removed", Author: "worker"})
	require.NoError(t, err)
	_, err = hub.DB.PurgeIssue(ctx, removed.ID, "worker", nil)
	require.NoError(t, err)
	baseline, err := hub.DB.FederationBindingByProject(ctx, p.ID)
	require.NoError(t, err)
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
	require.Error(t, runner.backfillHistory(ctx, newMoveCredentialStore(), nil))
	h, err := s.FederationHistory(ctx, id)
	require.NoError(t, err)
	require.NotEmpty(t, h.LastError)
	require.NoError(t, runner.backfillHistory(ctx, spoke.credentials, nil))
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
	for i := range federationPollLimit {
		_, _, err = hub.DB.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "worker", Body: fmt.Sprint(i)})
		require.NoError(t, err)
	}
	last, err := hub.DB.MaxEventID(ctx)
	require.NoError(t, err)
	spoke := newMoveDeliverySpoke(t, hub, projects[1:])
	s := spoke.env.DB
	id := spoke.projects[0].ID
	require.NoError(t, s.ResetFederatedProject(ctx, id, last+1, last))
	require.NoError(t, s.RequestFederationHistory(ctx, id))
	run := func() {
		r := Runner{DB: s}
		require.NoError(t, r.backfillHistory(ctx, spoke.credentials, nil))
	}
	run()
	h, err := s.FederationHistory(ctx, id)
	require.NoError(t, err)
	require.Equal(t, "backfilling", h.State)
	require.Positive(t, h.AfterID)
	push, _, err := s.CreateIssue(ctx, db.CreateIssueParams{ProjectID: id, Title: "push", Author: "worker"})
	require.NoError(t, err)
	pull, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "pull", Author: "worker"})
	require.NoError(t, err)
	require.NoError(t, spoke.sync(t, 0))
	_, err = hub.DB.IssueByUID(ctx, push.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	_, err = s.IssueByUID(ctx, pull.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	run()
	h, err = s.FederationHistory(ctx, id)
	require.NoError(t, err)
	require.Equal(t, "complete", h.State)
	n, err := s.FederationHistoryCount(ctx, issue.UID)
	require.NoError(t, err)
	require.EqualValues(t, federationPollLimit+1, n)
	rows, err := s.EventsAfter(ctx, db.EventsAfterParams{Backfilled: true, IssueUID: moved.UID, Limit: 10})
	require.NoError(t, err)
	for _, row := range rows {
		require.NotEqual(t, "issue.created", row.Type)
	}
}
