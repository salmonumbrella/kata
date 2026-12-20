package dbtest

import (
	"encoding/json/jsontext"
	"fmt"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

// RunFederationDifferential checks the committed rows before any repair or
// rebuild can mask a bad batch. Run the named seed and width to replay a failure.
func RunFederationDifferential(t *testing.T, store db.Storage) {
	for _, seed := range []uint64{0, 17, 1363} {
		for _, width := range []int{1, 3, 10} {
			name := fmt.Sprintf("seed-%d-width-%d", seed, width)
			t.Run(name, func(t *testing.T) {
				ctx := t.Context()
				project, err := store.CreateProject(ctx, name)
				require.NoError(t, err)
				_, err = store.EnableProjectFederation(ctx, project.ID, "worker")
				require.NoError(t, err)
				origin := mustUID(t)
				stream := differentialStream(t, project, origin, seed)
				for start := 0; start < len(stream); start += width {
					end := min(start+width, len(stream))
					t.Logf("delivery [%d,%d) of %d", start, end, len(stream))
					batch := db.FederationIngestParams{ProjectID: project.ID, SpokeInstanceUID: origin, EventFeatures: db.SupportedEventFeatures}
					for i := start; i < end; i++ {
						batch.Events = append(batch.Events, db.FederationIngestEvent{SourceEventID: int64(i + 1), Event: stream[i]})
					}
					result, err := store.IngestFederationEvents(ctx, batch)
					require.NoError(t, err)
					require.Equal(t, len(batch.Events), result.Accepted)
					checkDifferentialRows(t, store, false, project)
					retry, err := store.IngestFederationEvents(ctx, batch)
					require.NoError(t, err)
					require.Equal(t, len(batch.Events), retry.Duplicates)
					checkDifferentialRows(t, store, false, project)
				}
				child, err := store.IssueByUID(ctx, *stream[0].IssueUID, db.IncludeDeletedYes)
				require.NoError(t, err)
				require.Empty(t, linkTargetUIDs(t, store, child.ID), "unlinking the replacement must not revive the first parent")
			})
		}
	}
	t.Run("reset", func(t *testing.T) { differentialReset(t, store) })
	t.Run("move-and-relay", func(t *testing.T) { differentialMoveAndRelay(t, store) })
}

func differentialStream(t *testing.T, project db.Project, origin string, seed uint64) []db.RemoteEvent {
	t.Helper()
	child, first, second, comment := mustUID(t), mustUID(t), mustUID(t), mustUID(t)
	event := func(id, kind string, clock int64, payload string) db.RemoteEvent {
		raw := jsontext.Value(payload)
		if kind == "issue.created" {
			raw = IssueDocument(t, id, raw)
		}
		return newRemoteEvent(t, project, &id, kind, "worker", origin, clock, raw)
	}
	events := []db.RemoteEvent{
		event(child, "issue.created", 100, `{"labels":["initial"],"links":[{"type":"parent","to_issue_uid":"`+first+`","author":"worker"}]}`),
		event(first, "issue.created", 101, `{"title":"First"}`),
		event(second, "issue.created", 102, `{"title":"Second"}`),
		event(child, "issue.links_changed", 103, `{"parent_set_uid":"`+second+`","updated_at":"2026-05-23T12:01:00Z"}`),
		event(child, "issue.links_changed", 104, `{"parent_removed_uid":"`+second+`","updated_at":"2026-05-23T12:02:00Z"}`),
		event(child, "issue.metadata_updated", 105, `{"diff":{"keep":{"from":null,"to":"yes"},"drop":{"from":null,"to":"old"}},"revision_new":2,"updated_at":"2026-05-23T12:03:00Z"}`),
		event(child, "issue.metadata_updated", 106, `{"diff":{"drop":{"from":"old","to":null}},"revision_new":3,"updated_at":"2026-05-23T12:04:00Z"}`),
		event(child, "issue.updated", 107, `{"title":"Earlier","body":"Keep","updated_at":"2026-05-23T12:05:00Z"}`),
		event(child, "issue.updated", 108, `{"title":"Later","updated_at":"2026-05-23T12:06:00Z"}`),
		event(child, "issue.commented", 109, `{"comment_uid":"`+comment+`","author":"worker","body":"Note","created_at":"2026-05-23T12:07:00Z"}`),
	}
	// Keep the primary creation first so the hub can authorize every edit.
	// Peer creations, parent operations and edits can arrive in any order.
	if seed != 0 {
		rng := rand.New(rand.NewPCG(seed, 1)) //nolint:gosec // Reproducible test permutations.
		rng.Shuffle(len(events)-1, func(i, j int) {
			events[i+1], events[j+1] = events[j+1], events[i+1]
		})
	}
	return events
}

// checkDifferentialRows deliberately uses the unscoped retained log, never
// the materializer's event selection or its affected-issue list.
func checkDifferentialRows(t *testing.T, store db.Storage, relay bool, projects ...db.Project) {
	t.Helper()
	ctx := t.Context()
	var history []db.FoldEvent
	var issues []db.Issue
	for _, project := range projects {
		rows, err := store.ListIssues(ctx, db.ListIssuesParams{ProjectID: project.ID})
		require.NoError(t, err)
		issues = append(issues, rows...)
		var after int64
		for {
			page, err := store.EventsAfter(ctx, db.EventsAfterParams{ProjectID: project.ID, AfterID: after, Limit: 100})
			require.NoError(t, err)
			if len(page) == 0 {
				break
			}
			for _, e := range page {
				after = e.ID
				// Project-scoped event feeds also include moves out.
				if e.ProjectID != project.ID {
					continue
				}
				f := db.FoldEvent{UID: e.UID, ProjectUID: e.ProjectUID, OriginInstanceUID: e.OriginInstanceUID,
					Type: e.Type, Actor: e.Actor, HLCPhysicalMS: e.HLCPhysicalMS, HLCCounter: e.HLCCounter,
					CreatedAt: e.CreatedAt.UTC().Format(time.RFC3339Nano), Payload: jsontext.Value(e.Payload)}
				f.IssueUID = db.EventIssueUID(e.IssueUID)
				f.RelatedIssueUID = db.EventIssueUID(e.RelatedIssueUID)
				history = append(history, f)
			}
		}
	}
	want := db.FoldEvents(history)
	require.Empty(t, want.Warnings)
	require.Len(t, issues, len(want.Issues))
	for _, issue := range issues {
		require.Contains(t, want.Issues, issue.UID)
		w := want.Issues[issue.UID]
		require.Equal(t, w.ProjectUID, issue.ProjectUID)
		require.Equal(t, w.Title, issue.Title)
		require.Equal(t, w.Body, issue.Body)
		require.Equal(t, w.Status, issue.Status)
		require.Equal(t, w.Author, issue.Author)
		require.Equal(t, w.Owner, issue.Owner)
		require.Equal(t, w.Priority, issue.Priority)
		require.JSONEq(t, string(want.IssueMetadata[issue.UID]), string(issue.Metadata))
		checkDifferentialEdges(t, store, issue, want, relay)
	}
}

func checkDifferentialEdges(t *testing.T, store db.Storage, issue db.Issue, want db.FoldProjection, relay bool) {
	t.Helper()
	ctx := t.Context()
	labels, err := store.LabelsByIssue(ctx, issue.ID)
	require.NoError(t, err)
	var expected, actual []string
	for key, state := range want.Labels {
		if key.IssueUID == issue.UID && state.Present {
			expected = append(expected, key.Label)
		}
	}
	for _, label := range labels {
		actual = append(actual, label.Label)
	}
	require.ElementsMatch(t, expected, actual)
	comments, err := store.CommentsByIssue(ctx, issue.ID)
	require.NoError(t, err)
	count := 0
	for _, c := range want.Comments {
		if c.IssueUID == issue.UID {
			count++
		}
	}
	require.Len(t, comments, count)
	for _, c := range comments {
		w := want.Comments[c.UID]
		require.Equal(t, issue.UID, w.IssueUID)
		require.Equal(t, w.Body, c.Body)
		require.Equal(t, w.Author, c.Author)
	}
	links, err := store.LinksByIssue(ctx, issue.ID)
	require.NoError(t, err)
	edges := map[db.FoldLinkKey]string{}
	for key, state := range want.Links {
		if !state.Present || (key.FromUID != issue.UID && key.ToUID != issue.UID) {
			continue
		}
		from, fromOK := want.Issues[key.FromUID]
		to, toOK := want.Issues[key.ToUID]
		if fromOK && toOK && (!relay || from.ProjectUID == to.ProjectUID) {
			edges[key] = state.Author
		}
	}
	require.Len(t, links, len(edges), "issue %s", issue.UID)
	for _, link := range links {
		key := db.FoldLinkKey{FromUID: link.FromIssueUID, ToUID: link.ToIssueUID, Type: link.Type}
		require.Contains(t, edges, key)
		require.Equal(t, edges[key], link.Author)
		delete(edges, key)
	}
}

func differentialReset(t *testing.T, store db.Storage) {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "differential-reset")
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
		HubProjectID: 42, HubProjectUID: project.UID, ReplayHorizonEventID: 1, Actor: "worker", Enabled: true,
	})
	require.NoError(t, err)
	origin := mustUID(t)
	stream := differentialStream(t, project, origin, 0)
	apply := func(events ...db.RemoteEvent) {
		inserted, err := store.InsertRemoteEvents(ctx, project.ID, events)
		require.NoError(t, err)
		require.Len(t, inserted, len(events))
		for _, ok := range inserted {
			require.True(t, ok)
		}
		require.NoError(t, store.MaterializeFederatedProject(ctx, project.ID))
		checkDifferentialRows(t, store, false, project)
	}
	apply(stream...)
	apply(newRemoteEvent(t, project, nil, "project.author_rewritten", "worker", origin, 110,
		jsontext.Value(`{"from":"worker","to":"editor","updated_at":"2026-05-23T12:08:00Z"}`)))
	require.NoError(t, store.ResetFederatedProject(ctx, project.ID, 2, 1))
	checkDifferentialRows(t, store, false, project)
	child := *stream[0].IssueUID
	_, err = store.IssueByUID(ctx, child, db.IncludeDeletedYes)
	require.ErrorIs(t, err, db.ErrNotFound)
	apply(newRemoteEvent(t, project, &child, "issue.snapshot", "editor", origin, 111,
		IssueDocument(t, child, jsontext.Value(`{"title":"Replacement","author":"editor"}`))))
}

func differentialMoveAndRelay(t *testing.T, store db.Storage) {
	ctx := t.Context()
	f := newRelayLinkBoundaryFixture(t, store, "differential-group", true)
	check := func(relay bool) { checkDifferentialRows(t, store, relay, f.project, f.sibling) }
	moving, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: f.project.ID, Title: "Moving", Author: "worker"})
	require.NoError(t, err)
	check(false)
	_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID: moving.ID, FromProjectID: f.project.ID, ToProjectID: f.sibling.ID, IfMatchRev: moving.Revision, Actor: "worker",
	})
	require.NoError(t, err)
	check(false)

	// Relay receipts outlive revocation. A non-root addition that resolves to
	// a different project must remain hidden even after the grant goes away.
	child, peer, origin := mustUID(t), mustUID(t), mustUID(t)
	grant, err := store.CreateRelayEnrollment(ctx, db.CreateRelayEnrollmentParams{
		ProjectID: f.project.ID, ParentTokenID: f.parentTokenID, SpokeInstanceUID: origin,
		ProtocolVersion: db.RelayProtocolVersion,
	})
	require.NoError(t, err)
	check(true)
	creation := newRemoteEvent(t, f.project, &child, "issue.created", "relay-member", origin, 300,
		IssueDocument(t, child, jsontext.Value(`{"author":"relay-member","links":[{"type":"blocks","to_issue_uid":"`+peer+`","author":"relay-member"}]}`)))
	body, err := db.EncodeRelaySourceEvent(creation)
	require.NoError(t, err)
	envelope, err := db.SealRelayEnvelope(db.RelayEnvelope{
		Version: db.RelayProtocolVersion, BindingUID: grant.Enrollment.RelayBindingUID,
		ProjectUID: f.project.UID, AuthorityUID: store.InstanceUID(), SenderInstanceUID: origin,
		ReceiverInstanceUID: store.InstanceUID(), Epoch: grant.Enrollment.RelayResetEpoch,
		Sequence: 1, Stream: db.RelayStreamEvent, Path: []string{origin},
		SourceUID: creation.EventUID, SourceHash: creation.ContentHash, Body: body,
	})
	require.NoError(t, err)
	writeCtx := db.WithRootAttribution(ctx, f.signer, "relay-member")
	_, err = store.AcceptRelayDeliveries(writeCtx, grant.Enrollment.RelayBindingUID, db.RelayBatch{
		Stream: db.RelayStreamEvent, Envelopes: []db.RelayEnvelope{envelope},
	})
	require.NoError(t, err)
	check(true)
	_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: f.sibling.ID, UID: peer, Title: "Peer", Author: "worker"})
	require.NoError(t, err)
	require.NoError(t, store.MaterializeFederatedProject(ctx, f.project.ID))
	check(true)
	require.NoError(t, store.RevokeFederationEnrollment(ctx, grant.Enrollment.ID))
	require.NoError(t, store.MaterializeFederatedProject(ctx, f.project.ID))
	check(true)
}
