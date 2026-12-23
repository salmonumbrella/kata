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
			})
		}
	}
	t.Run("reset", func(t *testing.T) { differentialReset(t, store) })
	t.Run("move-and-relay", func(t *testing.T) { differentialMoveAndRelay(t, store) })
}

func differentialStream(t *testing.T, project db.Project, origin string, seed uint64) []db.RemoteEvent {
	t.Helper()
	child, first, second, snapshot := mustUID(t), mustUID(t), mustUID(t), mustUID(t)
	event := func(id, kind string, clock int64, payload string) db.RemoteEvent {
		raw := jsontext.Value(payload)
		if kind == "issue.created" || kind == "issue.snapshot" {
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
		event(child, "issue.links_changed", 109, `{"blocks_added_uids":["`+second+`"]}`),
	}

	// Keep the primary creation first so the hub can authorize every edit.
	// Peer creations, parent operations and edits can arrive in any order.
	if seed != 0 {
		rng := rand.New(rand.NewPCG(seed, 1)) //nolint:gosec // Reproducible test permutations.
		rng.Shuffle(len(events)-1, func(i, j int) {
			events[i+1], events[j+1] = events[j+1], events[i+1]
		})
	}
	// Preserve comment/edit dependencies and deliver the related link late.
	for i, kind := range []byte{5, 6, 7, 8, 9, 19, 1, 2, 3, 4, 15} {
		typ, payload := IncrementalFuzzPayload(kind, child, first, 0)
		clock := int64(110 + i)
		if typ == "issue.linked" {
			clock = 102
		}
		events = append(events, event(child, typ, clock, payload))
	}
	return append(events, event(snapshot, "issue.snapshot", 121, `{"title":"Adopted"}`))
}

// checkDifferentialRows deliberately uses the unscoped retained log, never
// the materializer's event selection or its affected-issue list.
func checkDifferentialRows(t *testing.T, store db.Storage, relay bool, projects ...db.Project) {
	t.Helper()
	ctx := t.Context()
	var history []db.FoldEvent
	var live, expected []string
	for _, project := range projects {
		rows, err := store.ListIssues(ctx, db.ListIssuesParams{ProjectID: project.ID})
		require.NoError(t, err)
		for _, row := range rows {
			live = append(live, row.UID)
		}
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
	for _, w := range want.SortedIssues() {
		if w.DeletedAt == nil {
			expected = append(expected, w.UID)
		}
		issue, err := store.IssueByUID(ctx, w.UID, db.IncludeDeletedYes)
		require.NoError(t, err)
		require.Equal(t, w.ClosedReason, issue.ClosedReason)
		checkTime(t, &w.CreatedAt, &issue.CreatedAt)
		checkTime(t, &w.UpdatedAt, &issue.UpdatedAt)
		checkTime(t, w.ClosedAt, issue.ClosedAt)
		checkTime(t, w.DeletedAt, issue.DeletedAt)
		checkTime(t, w.AssignmentExpiresOn, issue.AssignmentExpiresOn)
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
	require.ElementsMatch(t, expected, live)
}

func checkTime(t *testing.T, stamp *string, actual *time.Time) {
	t.Helper()
	if stamp == nil {
		require.Nil(t, actual)
		return
	}
	expected, err := db.ParseFederatedTimestamp(*stamp)
	require.NoError(t, err)
	require.NotNil(t, actual)
	require.True(t, expected.Equal(*actual), "want %v, got %v", expected, actual)
}

func checkDifferentialEdges(t *testing.T, store db.Storage, issue db.Issue, want db.FoldProjection, relay bool) {
	t.Helper()
	ctx := t.Context()
	labels, err := store.LabelsByIssue(ctx, issue.ID)
	require.NoError(t, err)
	var expected, actual []string
	for _, key := range want.PresentLabels() {
		if key.IssueUID == issue.UID {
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
		require.Equal(t, w.Teammate, c.Teammate)
		checkTime(t, &w.CreatedAt, &c.CreatedAt)
		if w.EditedAt != "" {
			checkTime(t, &w.EditedAt, c.EditedAt)
		} else {
			require.Nil(t, c.EditedAt)
		}
	}
	links, err := store.LinksByIssue(ctx, issue.ID)
	require.NoError(t, err)
	edges := map[db.FoldLinkKey]string{}
	for _, edge := range want.PresentLinks() {
		key := edge.Key
		if key.FromUID != issue.UID && key.ToUID != issue.UID {
			continue
		}
		from, fromOK := want.Issues[key.FromUID]
		to, toOK := want.Issues[key.ToUID]
		if fromOK && toOK && (!relay || from.ProjectUID == to.ProjectUID) {
			edges[key] = edge.State.Author
		}
	}
	require.Len(t, links, len(edges), "issue %s", issue.UID)
	for _, link := range links {
		key := db.FoldLinkKey{FromUID: link.FromIssueUID, ToUID: link.ToIssueUID, Type: link.Type}
		// Stores order related endpoints by row ID, the fold by UID.
		if key.Type == "related" && key.FromUID > key.ToUID {
			key.FromUID, key.ToUID = key.ToUID, key.FromUID
		}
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
		var uids []string
		for i, ok := range inserted {
			uids = append(uids, events[i].EventUID)
			require.True(t, ok)
		}
		require.NoError(t, db.MaterializeFederatedEvents(ctx, store, project.ID, uids))
		checkDifferentialRows(t, store, false, project)
	}
	apply(stream...)
	apply(newRemoteEvent(t, project, nil, "project.author_rewritten", "worker", origin, 122,
		jsontext.Value(`{"from":"worker","to":"editor","updated_at":"2026-05-23T12:08:00Z"}`)))
	require.NoError(t, store.ResetFederatedProject(ctx, project.ID, 2, 1))
	checkDifferentialRows(t, store, false, project)
	child := *stream[0].IssueUID
	_, err = store.IssueByUID(ctx, child, db.IncludeDeletedYes)
	require.ErrorIs(t, err, db.ErrNotFound)
	apply(newRemoteEvent(t, project, &child, "issue.snapshot", "editor", origin, 123,
		IssueDocument(t, child, jsontext.Value(`{"title":"Replacement","author":"editor"}`))))
}

func differentialMoveAndRelay(t *testing.T, store db.Storage) {
	ctx := t.Context()
	source, target, moving, move := federatedRehomeFixture(t, store, "differential")
	for range 2 {
		replayFederatedRehome(t, store, target, move, "push")
		checkDifferentialRows(t, store, false, source, target)
	}
	got, err := store.IssueByUID(ctx, moving.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, target.ID, got.ProjectID)
	f := newRelayLinkBoundaryFixture(t, store, "differential-group", true)
	check := func() { checkDifferentialRows(t, store, true, f.project, f.sibling) }
	// Relay receipts outlive revocation. A non-root addition that resolves to
	// a different project must remain hidden even after the grant goes away.
	child, peer, origin := mustUID(t), mustUID(t), mustUID(t)
	grant, err := store.CreateRelayEnrollment(ctx, db.CreateRelayEnrollmentParams{
		ProjectID: f.project.ID, ParentTokenID: f.parentTokenID, SpokeInstanceUID: origin,
		ProtocolVersion: db.RelayProtocolVersion,
	})
	require.NoError(t, err)
	check()
	creation := newRemoteEvent(t, f.project, &child, "issue.created", "relay-member", origin, 300,
		IssueDocument(t, child, jsontext.Value(`{"author":"relay-member","links":[{"type":"blocks","to_issue_uid":"`+peer+`","author":"relay-member"}]}`)))
	body := mustEncodeRelaySourceEvent(t, creation)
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
	check()
	_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: f.sibling.ID, UID: peer, Title: "Peer", Author: "worker"})
	require.NoError(t, err)
	require.NoError(t, store.MaterializeFederatedProject(ctx, f.project.ID))
	check()
	require.NoError(t, store.RevokeFederationEnrollment(ctx, grant.Enrollment.ID))
	require.NoError(t, store.MaterializeFederatedProject(ctx, f.project.ID))
	check()
}

// IncrementalFuzzPayload supplies events for incremental ingest and replay tests.
func IncrementalFuzzPayload(kind byte, uid, peer string, value int) (string, string) {
	prefix := `"issue_uid":"` + uid + `",`
	stamp := `"2026-05-23T12:00:00.000Z"`
	comment := `"comment_uid":"01HZNQ7VFPK1XGD8R5MABE` + uid[len(uid)-4:] + `",`
	switch kind % 24 {
	case 0:
		return "issue.updated", `{` + prefix + fmt.Sprintf(`"title":"work %d","body":"body λ %d"}`, value, value)
	case 1:
		return "issue.closed", `{` + prefix + `"reason":"done","closed_at":` + stamp + `}`
	case 2:
		return "issue.reopened", `{` + prefix + `"reopened_at":` + stamp + `}`
	case 3:
		return "issue.soft_deleted", `{` + prefix + `"deleted_at":` + stamp + `}`
	case 4:
		return "issue.restored", `{` + prefix + `"restored_at":` + stamp + `}`
	case 5:
		return "issue.commented", `{` + prefix + comment + `"author":"tester","teammate":"worker-a","body":"comment","created_at":` + stamp + `}`
	case 6:
		return "issue.comment_edited", `{` + prefix + comment + `"body":"edited comment"}`
	case 7:
		return "issue.labeled", `{` + prefix + `"label":"area:db"}`
	case 8:
		return "issue.unlabeled", `{` + prefix + `"label":"area:db"}`
	case 9:
		return "issue.assigned", `{` + prefix + `"owner":"worker-a"}`
	case 10:
		return "issue.unassigned", `{` + prefix + `"owner":null}`
	case 11:
		return "issue.priority_set", `{` + prefix + `"priority":2}`
	case 12:
		return "issue.priority_cleared", `{` + prefix + `"old_priority":2}`
	case 13:
		return "issue.metadata_updated", `{` + prefix + fmt.Sprintf(`"diff":{"area":{"from":null,"to":"value-%d"}}}`, value)
	case 14:
		return "project.metadata_updated", fmt.Sprintf(`{"diff":{"area":{"from":null,"to":"value-%d"}}}`, value)
	case 15:
		return "issue.linked", `{` + prefix + `"from_uid":"` + uid + `","to_uid":"` + peer + `","type":"related","created_at":` + stamp + `}`
	case 16:
		return "issue.unlinked", `{` + prefix + `"from_uid":"` + uid + `","to_uid":"` + peer + `","type":"related"}`
	case 17:
		return "issue.links_changed", `{` + prefix + `"related_added_uids":["` + peer + `"]}`
	case 18:
		return "issue.links_changed", `{` + prefix + `"related_removed_uids":["` + peer + `"]}`
	case 19:
		return "issue.assignment_renewed", `{` + prefix + `"owner":"worker-a","assignment_expires_on":` + stamp + `}`
	case 20:
		return "issue.assignment_expired", `{` + prefix + `"owner":null,"previous_owner":"worker-a","assignment_expires_on":` + stamp + `}`
	case 21:
		return "issue.updated", `{` + prefix + `"status":"closed","closed_reason":"done","closed_at":` + stamp + `}`
	case 22:
		return "issue.updated", `{` + prefix + `"created_at":"2025-01-01T00:00:00.000Z"}`
	default:
		return "issue.external_field_resolved", `{` + prefix + `"field":"status"}`
	}
}
