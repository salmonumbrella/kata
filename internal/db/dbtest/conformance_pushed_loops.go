package dbtest

import (
	"encoding/json/jsontext"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/uid"
)

func checkPushedLoops(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	p, err := store.CreateProject(ctx, "loops")
	require.NoError(t, err)
	_, err = store.EnableProjectFederation(ctx, p.ID, "worker")
	require.NoError(t, err)
	peer, err := uid.New()
	require.NoError(t, err)
	create := func(project db.Project, title string) db.Issue {
		i, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: title, Author: "worker"})
		require.NoError(t, err)
		return i
	}
	var seq int64
	push := func(i, target db.Issue, at time.Time, reason, kind string) db.FederationIngestParams {
		seq++
		payload := fmt.Sprintf(`{"reason":%q,"closed_at":%q,"evidence":[{"type":%q,"issue_ref":%q}]}`, reason, at.UTC().Format(time.RFC3339Nano), kind, target.UID)
		if reason == "done" {
			payload = fmt.Sprintf(`{"reason":"done","closed_at":%q}`, at.UTC().Format(time.RFC3339Nano))
		}
		e := NewRemoteEvent(t, p, &i.UID, "issue.closed", "worker", peer, time.Now().UnixMilli()+seq, jsontext.Value(payload))
		return db.FederationIngestParams{ProjectID: p.ID, SpokeInstanceUID: peer, Events: []db.FederationIngestEvent{{Event: e, SourceEventID: seq}}}
	}
	ingest := func(params db.FederationIngestParams) db.FederationIngestResult {
		t.Helper()
		r, err := store.IngestFederationEvents(ctx, params)
		require.NoError(t, err)
		return r
	}
	status := func(i db.Issue) string {
		current, err := store.IssueByID(ctx, i.ID)
		require.NoError(t, err)
		return current.Status
	}
	a, b := create(p, "Export slow"), create(p, "Export takes minutes")
	b, _, _, err = store.CloseIssue(ctx, b.ID, "duplicate", "worker", "same work", []db.Evidence{{Type: "duplicate-of", IssueRef: a.UID}})
	require.NoError(t, err)
	params := push(a, b, b.ClosedAt.Add(-time.Hour), "duplicate", "duplicate-of")
	r := ingest(params)
	require.Equal(t, []string{"closed", "open"}, []string{status(a), status(b)})
	require.Len(t, r.Events, 2)
	require.Equal(t, "issue.reopened", r.Events[1].Type)
	require.Equal(t, db.SystemActor, r.Events[1].Actor)
	require.Equal(t, b.UID, *r.Events[1].IssueUID)
	require.Contains(t, r.InsertedEventUIDs, r.Events[1].UID)
	require.Empty(t, ingest(params).Events)
	again := ingest(push(b, a, time.Now(), "duplicate", "duplicate-of"))
	require.Len(t, again.Events, 2)
	require.Equal(t, "open", status(b))
	_, _, changed, err := store.CloseIssue(ctx, b.ID, "done", "worker", "fixed", nil)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, "closed", status(b))

	other, err := store.CreateProject(ctx, "other")
	require.NoError(t, err)
	for _, tc := range []struct {
		name, reason, kind string
		project            db.Project
		offset             time.Duration
	}{
		{"later", "duplicate", "duplicate-of", p, time.Hour},
		{"replacement", "superseded", "superseded-by", p, time.Hour},
		{"deleted", "duplicate", "duplicate-of", p, -time.Hour},
		{"cross-project", "duplicate", "duplicate-of", other, -time.Hour},
	} {
		a, b := create(p, tc.name), create(tc.project, "target")
		b, _, _, err = store.CloseIssue(ctx, b.ID, tc.reason, "worker", "same work", []db.Evidence{{Type: tc.kind, IssueRef: a.UID}})
		require.NoError(t, err)
		if tc.name == "deleted" {
			_, _, _, err = store.SoftDeleteIssue(ctx, b.ID, "worker", "obsolete")
			require.NoError(t, err)
		}
		r := ingest(push(a, b, b.ClosedAt.Add(tc.offset), tc.reason, tc.kind))
		require.Len(t, r.Events, 2, tc.name)
		require.Equal(t, "open", status(a), tc.name)
		if tc.name != "deleted" {
			require.Equal(t, "closed", status(b), tc.name)
		}
	}
	for _, doneFirst := range []bool{false, true} {
		a, b := create(p, "loop"), create(p, "later done")
		at := time.Now()
		ingest(push(b, a, at, "duplicate", "duplicate-of"))
		done := push(b, db.Issue{}, at.Add(time.Hour), "done", "")
		loop := push(a, b, at.Add(-time.Hour), "duplicate", "duplicate-of")
		if doneFirst {
			ingest(done)
			ingest(loop)
		} else {
			ingest(loop)
			ingest(done)
		}
		got, err := store.IssueByID(ctx, b.ID)
		require.NoError(t, err)
		assert.True(t, got.ClosedReason != nil && *got.ClosedReason == "done", "done first: %t", doneFirst)
	}

	a, b = create(p, "duplicate"), create(p, "claimed")
	b, _, _, err = store.CloseIssue(ctx, b.ID, "duplicate", "worker", "same work", []db.Evidence{{Type: "duplicate-of", IssueRef: a.UID}})
	require.NoError(t, err)
	binding, _, err := store.CreateExternalRootBinding(ctx, db.CreateExternalRootBindingParams{
		ProjectID: p.ID, IssueID: b.ID, ConnectorInstance: "notes", ExternalRootKey: "claimed",
		ExternalAccountKey: "account", Actor: "worker", ReceiveCommentsAfter: time.Now().UTC(),
	})
	require.NoError(t, err)
	now := time.Now().UTC()
	_, acquired, err := store.ClaimExternalRootBinding(ctx, binding.ID, "completion-claim", now, now.Add(-time.Minute))
	require.NoError(t, err)
	require.True(t, acquired)
	ingest(push(a, b, b.ClosedAt.Add(-time.Hour), "duplicate", "duplicate-of"))
	assert.Equal(t, []string{"closed", "open"}, []string{status(a), status(b)}, "claimed")

	a, b = create(p, "deleted A"), create(p, "deleted B")
	ingest(push(b, a, time.Now(), "duplicate", "duplicate-of"))
	for _, task := range []db.Issue{a, b} {
		_, _, _, err = store.SoftDeleteIssue(ctx, task.ID, "worker", "obsolete")
		require.NoError(t, err)
	}
	ingest(push(a, b, time.Now(), "duplicate", "duplicate-of"))
	for _, task := range []db.Issue{a, b} {
		_, _, changed, err := store.RestoreIssue(ctx, task.ID, "worker")
		require.NoError(t, err)
		require.True(t, changed)
	}
	assert.ElementsMatch(t, []string{"open", "closed"}, []string{status(a), status(b)}, "restored")

	missing, err := uid.New()
	require.NoError(t, err)
	orphan := create(p, "missing successor")
	require.Len(t, ingest(push(orphan, db.Issue{UID: missing}, time.Now(), "duplicate", "duplicate-of")).Events, 1)
	require.Equal(t, "closed", status(orphan))

	for _, order := range [][3]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}} {
		tasks := []db.Issue{create(p, "A"), create(p, "B"), create(p, "C")}
		at := time.Now()
		for step, i := range order {
			result := ingest(push(tasks[i], tasks[(i+1)%3], at.Add(time.Duration(i)*time.Hour), "duplicate", "duplicate-of"))
			if step == 2 {
				require.Len(t, result.Events, 2)
				require.Equal(t, tasks[2].UID, *result.Events[1].IssueUID)
			} else {
				require.Len(t, result.Events, 1)
			}
		}
		require.Equal(t, []string{"closed", "closed", "open"}, []string{status(tasks[0]), status(tasks[1]), status(tasks[2])}, order)
	}
	return nil
}

func checkRelayedLoops(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	pair := func(p db.Project) (db.Issue, db.Issue) {
		a, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "A", Author: "relay-member"})
		require.NoError(t, err)
		b, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "B", Author: "relay-member"})
		require.NoError(t, err)
		_, _, _, err = store.CloseIssue(ctx, b.ID, "duplicate", "relay-member", "same work", []db.Evidence{{Type: "duplicate-of", IssueRef: a.UID}})
		require.NoError(t, err)
		return a, b
	}
	closeEvent := func(p db.Project, peer string, a, b db.Issue) db.RemoteEvent {
		payload := fmt.Sprintf(`{"reason":"duplicate","closed_at":"2025-10-19T12:00:00Z","evidence":[{"type":"duplicate-of","issue_ref":%q}]}`, b.UID)
		return NewRemoteEvent(t, p, &a.UID, "issue.closed", "relay-member", peer, time.Now().UnixMilli()+1000, jsontext.Value(payload))
	}
	project, peer, offer := relayOffers(t, store, "relay-loops")
	a, b := pair(project)
	result, err := offer(1, closeEvent(project, peer, a, b))
	require.NoError(t, err)
	require.Len(t, result.InsertedEvents, 2)
	require.Equal(t, "issue.reopened", result.InsertedEvents[1].Type)
	require.Equal(t, db.SystemActor, result.InsertedEvents[1].Actor)
	require.Equal(t, b.UID, *result.InsertedEvents[1].IssueUID)

	middle, err := store.CreateProject(ctx, "middle-loops")
	require.NoError(t, err)
	a, b = pair(middle)
	root, err := uid.New()
	require.NoError(t, err)
	binding, err := uid.New()
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: middle.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: 42, HubProjectUID: middle.UID, Actor: "relay-member", PushEnabled: true, Enabled: true})
	require.NoError(t, err)
	child, forward := relayChildOffers(t, store, middle, root, binding)
	result, err = forward(1, closeEvent(middle, child, a, b))
	require.NoError(t, err)
	require.Len(t, result.InsertedEvents, 1)
	for _, task := range []db.Issue{a, b} {
		got, err := store.IssueByID(ctx, task.ID)
		require.NoError(t, err)
		require.Equal(t, "closed", got.Status)
	}
	return nil
}
