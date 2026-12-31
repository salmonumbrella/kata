// Package claimnext holds the storage conformance checks for claiming the next ready issue.
package claimnext

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/uid"
)

func nextClaim(store db.Storage, actor string) db.ClaimNextReadyParams {
	return db.ClaimNextReadyParams{
		Actor: actor, Now: time.Date(2035, 1, 2, 12, 0, 0, 0, time.UTC),
		Principal: db.ClaimPrincipal{HolderInstanceUID: store.InstanceUID(), Holder: actor, ClientKind: "agent"},
	}
}

func createIssue(t *testing.T, store db.Storage, projectID int64, title string) db.Issue {
	t.Helper()
	issue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: projectID, Title: title, Author: "author"})
	require.NoError(t, err)
	return issue
}

// AfterMerge checks that a retry key still finds its issue after a project merge.
func AfterMerge(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	p := nextClaim(store, "worker")
	p.IdempotencyKey = "run"
	p.TTL = time.Hour
	claim := func(name string) db.Project {
		t.Helper()
		project, err := store.CreateProject(ctx, name)
		require.NoError(t, err)
		createIssue(t, store, project.ID, name)
		p.IdempotencyFingerprint = project.UID
		result, err := store.ClaimNextReady(ctx, project.ID, p)
		require.NoError(t, err)
		require.True(t, result.Changed)
		return project
	}
	target, source := claim("target"), claim("source")
	_, err := store.MergeProjects(ctx, db.MergeProjectsParams{SourceProjectID: source.ID, TargetProjectID: target.ID, Actor: "operator"})
	require.NoError(t, err)
	p.IdempotencyFingerprint = target.UID
	replay, err := store.ClaimNextReady(ctx, target.ID, p)
	require.NoError(t, err)
	require.False(t, replay.Changed)
	require.Equal(t, "target", replay.Issue.Title)
	return nil
}

// Concurrent checks that parallel claims never share an issue.
func Concurrent(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "concurrent-queue")
	require.NoError(t, err)
	var want []int64
	for i := range 2 {
		issue := createIssue(t, store, project.ID, fmt.Sprintf("work %d", i))
		want = append(want, issue.ID)
	}
	run := func(keyed bool) {
		type attempt struct {
			result db.ClaimResult
			err    error
		}
		var attempts [3]attempt
		var workers sync.WaitGroup
		start := make(chan struct{})
		for i := range attempts {
			workers.Go(func() {
				p := nextClaim(store, fmt.Sprintf("worker-%d", i))
				if keyed {
					p = nextClaim(store, "shared-worker")
					p.IdempotencyKey = "shared"
					p.IdempotencyFingerprint = "same-request"
					p.TTL = time.Hour
				}
				<-start
				attempts[i].result, attempts[i].err = store.ClaimNextReady(ctx, project.ID, p)
			})
		}
		close(start)
		workers.Wait()
		if keyed {
			var claimed []int64
			var uid string
			for _, a := range attempts {
				require.NoError(t, a.err)
				if a.result.Changed {
					claimed = append(claimed, a.result.Issue.ID)
					uid = a.result.Issue.UID
				}
			}
			require.Len(t, claimed, 1)
			for _, a := range attempts {
				if !a.result.Changed {
					require.Equal(t, "same-request", a.result.ReplayFingerprint)
					require.Equal(t, uid, a.result.Issue.UID)
				}
			}
			_, _, _, err = store.UpdateOwner(ctx, claimed[0], nil, "shared-worker")
			require.NoError(t, err)
			return
		}
		var got []int64
		for i, a := range attempts {
			require.NoError(t, a.err)
			if !a.result.Changed {
				require.Zero(t, a.result)
				continue
			}
			require.NotNil(t, a.result.Issue.Owner)
			require.Equal(t, fmt.Sprintf("worker-%d", i), *a.result.Issue.Owner)
			require.Len(t, a.result.Events, 1)
			require.NotContains(t, a.result.Event.Payload, "idempotency_key")
			got = append(got, a.result.Issue.ID)
		}
		require.ElementsMatch(t, want, got)
	}
	run(true)
	run(false)
	return nil
}

// Selection checks filters, blockers, owners, and issue scope.
func Selection(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "selection")
	require.NoError(t, err)
	p := nextClaim(store, "worker")
	p.Filter = db.ReadyIssuesFilter{Labels: []string{"queue", "urgent"}, ExcludeLabels: []string{"paused"}}
	add := func(title string, priority int64, labels ...string) db.Issue {
		t.Helper()
		if labels == nil {
			labels = []string{"queue", "urgent"}
		}
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: title, Author: "author", Priority: &priority, Labels: labels})
		require.NoError(t, err)
		return issue
	}
	first, second := add("first", 1), add("second", 3)
	blocked := add("blocked", 0)
	_, err = store.CreateLink(ctx, db.CreateLinkParams{FromIssueID: first.ID, ToIssueID: blocked.ID, Type: "blocks", Author: "author"})
	require.NoError(t, err)
	_, _, _, err = store.UpdateOwner(ctx, add("owned by worker", 0).ID, new("worker"), "worker")
	require.NoError(t, err)
	add("excluded", 0, "queue", "urgent", "paused")
	add("missing", 0, "queue")
	root := add("subtree root", 4)
	p.Filter.IssueScope = &db.APITokenScope{Kind: db.APITokenScopeIssueSubtree, ProjectUID: project.UID, RootIssueUID: root.UID}
	scoped, err := store.ClaimNextReady(ctx, project.ID, p)
	require.NoError(t, err)
	require.Equal(t, root.ID, scoped.Issue.ID)
	empty, err := store.ClaimNextReady(ctx, project.ID, p)
	require.NoError(t, err)
	require.Zero(t, empty)
	p.Filter.IssueScope = nil
	for _, id := range []int64{first.ID, second.ID, 0} {
		result, err := store.ClaimNextReady(ctx, project.ID, p)
		require.NoError(t, err)
		require.Equal(t, id, result.Issue.ID)
	}
	return nil
}

// Leases checks that only the lease holder can claim a leased issue.
func Leases(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "hub-project")
	require.NoError(t, err)
	leased := createIssue(t, store, project.ID, "leased")
	_, err = store.EnableProjectFederation(ctx, project.ID, "author")
	require.NoError(t, err)
	p := nextClaim(store, "worker")
	p.Principal.AuthenticatedHost = true
	priority := int64(0)
	_, _, _, err = store.UpdatePriority(ctx, leased.ID, &priority, "author")
	require.NoError(t, err)
	previous, err := store.ClaimOwner(ctx, db.ClaimOwnerParams{IssueID: leased.ID, Actor: "previous", TTL: time.Hour, Now: p.Now.Add(-time.Hour)})
	require.NoError(t, err)
	lease, err := store.AcquireClaim(ctx, db.AcquireClaimParams{ProjectID: project.ID, IssueRef: leased.UID, Principal: p.Principal, ClaimKind: "timed", TTL: time.Hour, Now: p.Now})
	require.NoError(t, err)
	require.True(t, lease.Granted)
	// Allow a different holder to take the next due row, without even
	// expiring the assignment on the skipped one.
	next := createIssue(t, store, project.ID, "next")
	for _, tc := range []struct {
		at     time.Time
		limit  int
		ids    []int64
		marked []bool
	}{
		{p.Now, 1, []int64{next.ID}, []bool{false}},
		{p.Now, 2, []int64{next.ID, leased.ID}, []bool{false, true}},
		{p.Now, 0, []int64{next.ID, leased.ID}, []bool{false, true}},
		{p.Now.Add(time.Hour), 1, []int64{leased.ID}, []bool{false}},
	} {
		filter := db.ReadyIssuesFilter{
			At: tc.at, PriorityFirst: true, Unowned: true, PreferUnleased: true,
			AllowedIssueIDs: []int64{leased.ID, next.ID},
		}
		local, err := store.ReadyIssues(ctx, project.ID, tc.limit, filter)
		require.NoError(t, err)
		global, err := store.ReadyIssuesGlobal(ctx, tc.limit, filter)
		require.NoError(t, err)
		if local == nil || global == nil {
			return fmt.Errorf("expected nonempty project and global ready results at %v with limit %d", tc.at, tc.limit)
		}
		require.Len(t, local, len(tc.ids))
		require.Len(t, global, len(tc.ids))
		for i, id := range tc.ids {
			require.Equal(t, id, local[i].ID)
			require.Equal(t, id, global[i].ID)
			require.Equal(t, tc.marked[i], local[i].ReadyKnownLease)
			require.Equal(t, tc.marked[i], global[i].ReadyKnownLease)
		}
	}
	other := p
	other.Principal.HolderInstanceUID, err = uid.New()
	require.NoError(t, err)
	result, err := store.ClaimNextReady(ctx, project.ID, other)
	require.NoError(t, err)
	require.Equal(t, next.ID, result.Issue.ID)
	unchanged, err := store.IssueByID(ctx, leased.ID)
	require.NoError(t, err)
	require.Equal(t, previous.Issue, unchanged)
	// The exact holder is eligible immediately.
	result, err = store.ClaimNextReady(ctx, project.ID, p)
	require.NoError(t, err)
	require.Equal(t, leased.ID, result.Issue.ID)
	timed := createIssue(t, store, project.ID, "timed")
	lease, err = store.AcquireClaim(ctx, db.AcquireClaimParams{ProjectID: project.ID, IssueRef: timed.UID, Principal: p.Principal, ClaimKind: "timed", TTL: time.Hour, Now: p.Now})
	require.NoError(t, err)
	require.True(t, lease.Granted)
	other.Now = p.Now.Add(time.Hour)
	result, err = store.ClaimNextReady(ctx, project.ID, other)
	require.NoError(t, err)
	require.Equal(t, timed.ID, result.Issue.ID)
	return nil
}

func SpokeDiscovery(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	now := nextClaim(store, "tester").Now
	p, err := store.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	a := createIssue(t, store, p.ID, "urgent")
	b := createIssue(t, store, p.ID, "other")
	_, _, _, err = store.UpdatePriority(ctx, a.ID, new(int64(0)), "tester")
	require.NoError(t, err)
	_, _, _, err = store.UpdatePriority(ctx, b.ID, new(int64(1)), "tester")
	require.NoError(t, err)

	route, err := store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: p.ID, Role: db.FederationRoleSpoke,
		HubURL: "https://hub.example", HubProjectID: 42, HubProjectUID: p.UID,
		Enabled: true, PushEnabled: true, Actor: "tester",
	})
	require.NoError(t, err)
	for _, issue := range []db.Issue{a, b} {
		id, err := uid.New()
		require.NoError(t, err)
		require.NoError(t, store.UpsertClaimCache(ctx, db.IssueClaim{
			ClaimUID: id, ProjectID: p.ID, IssueID: issue.ID, IssueUID: issue.UID,
			Holder: "other", HolderInstanceUID: store.InstanceUID(),
			ClaimKind: "hard", AcquiredAt: now, UpdatedAt: now, Revision: 1,
		}))
	}

	hint := func(issue db.Issue) db.ReadyDenial {
		return db.ReadyDenial{
			ProjectID: p.ID, ProjectUID: p.UID, IssueUID: issue.UID,
			HubURL: route.HubURL, HubProjectID: route.HubProjectID,
			HubProjectUID: route.HubProjectUID, Actor: route.Actor,
			CreatedAt: route.CreatedAt, Until: now.Add(2 * time.Minute),
		}
	}
	check := func(at time.Time, denied []db.ReadyDenial, want db.Issue, marked bool) int64 {
		t.Helper()
		for i := range denied {
			denied[i].Order = int64(i + 10)
		}
		f := db.ReadyIssuesFilter{
			At: at, PreferUnleased: true, Unowned: true, PriorityFirst: true,
			Denials: denied, AllowedIssueIDs: []int64{a.ID, b.ID},
		}
		local, err := store.ReadyIssues(ctx, p.ID, 1, f)
		require.NoError(t, err)
		global, err := store.ReadyIssuesGlobal(ctx, 1, f)
		require.NoError(t, err)
		if local == nil || global == nil {
			t.Error("expected both ready queries to return an issue")
			return 0
		}
		require.Len(t, local, 1)
		require.Len(t, global, 1)
		require.Equal(t, want.ID, local[0].ID)
		require.Equal(t, want.ID, global[0].ID)
		require.Equal(t, marked, local[0].ReadyKnownLease)
		require.Equal(t, marked, global[0].ReadyKnownLease)
		require.Equal(t, local[0].ReadyRefusalOrder, global[0].ReadyRefusalOrder)
		return local[0].ReadyRefusalOrder
	}

	require.Zero(t, check(now, nil, a, true))
	require.Zero(t, check(now, []db.ReadyDenial{hint(a)}, b, true))
	require.Equal(t, int64(10), check(now, []db.ReadyDenial{hint(b), hint(a)}, b, true))
	check(now.Add(time.Minute), nil, a, false)
	check(now.Add(time.Minute), []db.ReadyDenial{hint(a)}, b, false)

	// Discovery expiry must not weaken the cached write gate.
	require.ErrorIs(t, store.CheckClaimGate(ctx, db.ClaimGateParams{
		ProjectID: p.ID, IssueRef: b.UID,
		Principal: nextClaim(store, "tester").Principal,
		Now:       now.Add(time.Minute),
	}), db.ErrClaimDenied)

	require.NoError(t, store.ApplyClaimStatus(ctx, p.ID, b.UID, db.ClaimStatus{
		HubNow: now.Add(2 * time.Second),
	}))
	check(now.Add(3*time.Second), []db.ReadyDenial{hint(a)}, b, false)

	// An observation from a negotiated binding cannot match a plain binding,
	// even when the issue and every ordinary binding field still match.
	negotiated := hint(a)
	negotiated.RelayConfig = `{"binding_uid":"different-binding"}`
	require.Zero(t, check(now.Add(time.Minute), []db.ReadyDenial{negotiated}, a, false))

	old := hint(a)
	route.HubURL = "https://replacement.example"
	_, err = store.UpsertFederationBinding(ctx, route)
	require.NoError(t, err)
	check(now.Add(time.Minute), []db.ReadyDenial{old}, a, false)
	return nil
}
