package dbtest

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/shortid"
)

// linkScopeSpoke is a second store that pulls the hub's pushed projects a few
// events at a time, the way a synced computer does.
type linkScopeSpoke struct {
	t      *testing.T
	store  db.Storage
	hub    *linkScopeHub
	joined []db.Project
	locals []db.Project
	cursor []int64
	pulled int
	// stuck is set once a pulled page is refused: the store pulls no further.
	stuck bool
}

// newLinkScopeSpoke opens a store that has joined the given hub projects. One
// that joins only some of them sees an issue leave when it moves to a project
// it has not joined, and arrive when it moves back.
func newLinkScopeSpoke(t *testing.T, hub *linkScopeHub, backend Backend, joined []db.Project) *linkScopeSpoke {
	t.Helper()
	ctx := t.Context()
	s := &linkScopeSpoke{t: t, store: backend.Open(t), hub: hub, joined: joined, cursor: make([]int64, len(joined))}
	t.Cleanup(func() { require.NoError(t, s.store.Close()) })
	for _, project := range joined {
		local, err := s.store.CreateProjectWithUID(ctx, "spoke-"+project.Name, project.UID)
		require.NoError(t, err)
		_, err = s.store.UpsertFederationBinding(ctx, db.FederationBinding{
			ProjectID: local.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
			HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true, PushEnabled: true, Actor: "tester",
		})
		require.NoError(t, err)
		s.locals = append(s.locals, local)
	}
	return s
}

// pull reads every joined project's feed to its end in pages of pageSize and
// applies each page as a pull does: store it, then materialize what it names.
func (s *linkScopeSpoke) pull(pageSize int) {
	s.t.Helper()
	ctx := s.t.Context()
	if s.stuck {
		return
	}
	for i, project := range s.joined {
		for {
			read, err := s.hub.store.ReadFederation(ctx, db.FederationReadParams{ProjectID: project.ID, AfterID: s.cursor[i], Limit: pageSize, Features: db.SupportedEventFeatures})
			require.NoError(s.t, err)
			if len(read.Events) == 0 {
				// A reset moves the cursor past history the feed no longer serves.
				s.cursor[i] = max(s.cursor[i], read.NextAfterID)
				if read.ResetAfterID == 0 {
					break
				}
				continue
			}
			events := make([]db.RemoteEvent, 0, len(read.Events))
			uids := make([]string, 0, len(read.Events))
			for _, event := range read.Events {
				events = append(events, remoteMoveEvent(event))
				uids = append(uids, event.UID)
			}
			_, err = s.store.InsertRemoteEvents(ctx, s.locals[i].ID, events)
			require.NoError(s.t, err)
			if err := db.MaterializeFederatedEvents(db.WithFederationPulledEventUIDs(ctx, uids), s.store, s.locals[i].ID, uids); err != nil {
				// The hub checks parent chains over both pushed projects. A
				// store that joined one of them replays fewer events and can
				// find a cycle the hub never had. Its pull then fails for good,
				// and a replay of its whole history must refuse the page too.
				require.ErrorIs(s.t, err, db.ErrFederationIngestValidation)
				require.ErrorIs(s.t, s.store.MaterializeFederatedProject(ctx, s.locals[i].ID), db.ErrFederationIngestValidation, "the full replay accepts a page the scoped replay refused")
				s.stuck = true
				return
			}
			s.cursor[i] = read.NextAfterID
			s.pulled += len(uids)
		}
	}
}

func (s *linkScopeSpoke) requireFullReplay(step string) {
	s.t.Helper()
	if s.stuck {
		return
	}
	requireLinksMatchFullReplay(s.t, s.store, s.locals, step+" on the pulling store")
}

// moveEvent builds a move of issueUID into to, carrying a snapshot that links
// it to a peer and, sometimes, claims a child.
func (h *linkScopeHub) moveEvent(issueUID string, from, to db.Project, late bool) db.RemoteEvent {
	h.t.Helper()
	short, err := shortid.Derive(issueUID, 10)
	require.NoError(h.t, err)
	links := fmt.Sprintf(`[{"type":"blocks","to_issue_uid":%q,"author":"member"}`, h.peerFor(to))
	if children := h.issuesIn(to); h.random.IntN(2) == 0 && len(children) > 0 {
		links += fmt.Sprintf(`,{"type":"parent","incoming":true,"to_issue_uid":%q,"author":"member"}`, h.pick(children))
	}
	payload := fmt.Sprintf(`{"issue_uid":%q,"from_project_uid":%q,"to_project_uid":%q,"from_short_id":%q,"to_short_id":%q,"snapshot":%s}`,
		issueUID, from.UID, to.UID, short, short, h.document(issueUID, links+"]"))
	return newRemoteEvent(h.t, to, &issueUID, "issue.moved", "member", h.origin, h.tick(late), []byte(payload))
}

// pushMove pushes a move of one issue between the two pushed projects, alone
// or in a batch with a link change. A late move sorts before events the hub
// already holds for the issue.
func (h *linkScopeHub) pushMove() bool {
	h.t.Helper()
	from, to := h.pushed[0], h.pushed[1]
	if h.random.IntN(2) == 0 {
		from, to = to, from
	}
	candidates := h.issuesIn(from)
	if len(candidates) < 3 {
		return false
	}
	issueUID := h.pick(candidates)
	events := []db.FederationIngestEvent{{SourceEventID: h.clock, Event: h.moveEvent(issueUID, from, to, h.random.IntN(5) == 0)}}
	if h.random.IntN(2) == 0 && len(h.issuesIn(to)) > 0 {
		event, created := h.event(to, "member", h.origin, true)
		if created == "" {
			events = append(events, db.FederationIngestEvent{SourceEventID: h.clock + 1, Event: event})
		}
	}
	if !h.ingest(to, events) {
		return false
	}
	h.home[issueUID] = to
	h.former[issueUID] = from
	h.moved = append(h.moved, issueUID)
	return true
}

// ingest pushes events to project. A batch the hub refuses must leave nothing
// behind.
func (h *linkScopeHub) ingest(project db.Project, events []db.FederationIngestEvent) bool {
	h.t.Helper()
	_, err := h.store.IngestFederationEvents(h.t.Context(), db.FederationIngestParams{ProjectID: project.ID, SpokeInstanceUID: h.origin, EventFeatures: db.SupportedEventFeatures, Events: events})
	if err != nil {
		require.ErrorIs(h.t, err, db.ErrFederationIngestValidation)
		h.requireFullReplay("refused push")
		return false
	}
	for _, in := range events {
		h.accepted = append(h.accepted, in.Event)
	}
	return true
}

// stray pushes a link change for a moved issue to the project it left, as a
// computer that has not yet seen the move does. Its clock falls on either side
// of the move.
func (h *linkScopeHub) stray() bool {
	h.t.Helper()
	if len(h.former) == 0 {
		return false
	}
	issues := make([]string, 0, len(h.former))
	for issueUID := range h.former {
		issues = append(issues, issueUID)
	}
	sortStrings(issues)
	issueUID := h.pick(issues)
	project := h.former[issueUID]
	peer := h.peerFor(project)
	payload := fmt.Sprintf(`{"issue_uid":%[1]q,"from_uid":%[1]q,"to_uid":%[2]q,"type":%[3]q}`, issueUID, peer, h.pick([]string{"related", "blocks", "parent"}))
	event := newRemoteEvent(h.t, project, &issueUID, "issue.linked", "member", h.origin, h.tick(h.random.IntN(2) == 0), []byte(payload))
	return h.ingest(project, []db.FederationIngestEvent{{SourceEventID: h.clock, Event: event}})
}

// relocate moves an issue, and its descendants, between the two pushed
// projects on the hub itself. A hub moves issues only between projects it
// shares, so no issue leaves its group.
func (h *linkScopeHub) relocate() bool {
	h.t.Helper()
	ctx := h.t.Context()
	from, to := h.pushed[0], h.pushed[1]
	if h.random.IntN(2) == 0 {
		from, to = to, from
	}
	candidates := h.issuesIn(from)
	if len(candidates) < 3 {
		return false
	}
	issue, err := h.store.IssueByUID(ctx, h.pick(candidates), db.IncludeDeletedNo)
	if err != nil || issue.ProjectID != from.ID {
		return false
	}
	out, err := h.store.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: from.ID, ToProjectID: to.ID, IfMatchRev: issue.Revision, Actor: "tester"})
	if err != nil {
		// The hub refuses some moves, such as one that would split a claim.
		return false
	}
	for _, moved := range out.Issues {
		h.home[moved.UID] = to
		h.former[moved.UID] = from
		h.moved = append(h.moved, moved.UID)
	}
	return true
}

// movedInParent pulls a child's parent link before the parent is known, then
// a move that brings the parent in from a project the store has not joined.
// The move is the page that makes the link storable, and it names the child
// nowhere.
func (s *linkScopeSpoke) movedInParent() {
	s.t.Helper()
	child, parent := mustUID(s.t), mustUID(s.t)
	s.apply(s.event(child, "issue.created", s.hub.document(child, "")),
		s.event(child, "issue.linked", fmt.Sprintf(`{"issue_uid":%[1]q,"from_uid":%[1]q,"to_uid":%[2]q,"type":"parent"}`, child, parent)))
	s.apply(s.moveIn(parent))
	s.requireParent(child, parent)
	s.requireFullReplay("parent moved in")
}

// apply stores events in the first joined project and materializes them, as
// one pulled page.
func (s *linkScopeSpoke) apply(events ...db.RemoteEvent) {
	s.t.Helper()
	ctx := s.t.Context()
	uids := make([]string, len(events))
	for i, event := range events {
		uids[i] = event.EventUID
	}
	_, err := s.store.InsertRemoteEvents(ctx, s.locals[0].ID, events)
	require.NoError(s.t, err)
	require.NoError(s.t, db.MaterializeFederatedEvents(db.WithFederationPulledEventUIDs(ctx, uids), s.store, s.locals[0].ID, uids))
}

func (s *linkScopeSpoke) event(issueUID, kind, payload string) db.RemoteEvent {
	return newRemoteEvent(s.t, s.joined[0], &issueUID, kind, "member", s.hub.origin, s.hub.tick(false), []byte(payload))
}

// moveIn builds a move of issueUID into the first joined project from a
// project the store has not joined.
func (s *linkScopeSpoke) moveIn(issueUID string) db.RemoteEvent {
	s.t.Helper()
	short, err := shortid.Derive(issueUID, 10)
	require.NoError(s.t, err)
	return s.event(issueUID, "issue.moved", fmt.Sprintf(`{"issue_uid":%q,"from_project_uid":%q,"to_project_uid":%q,"from_short_id":%q,"to_short_id":%q,"snapshot":%s}`,
		issueUID, s.hub.outside.UID, s.joined[0].UID, short, short, s.hub.document(issueUID, "")))
}

func (s *linkScopeSpoke) requireParent(child, parent string) {
	s.t.Helper()
	stored, err := s.store.IssueByUID(s.t.Context(), child, db.IncludeDeletedNo)
	require.NoError(s.t, err)
	link, err := s.store.ParentOf(s.t.Context(), stored.ID)
	require.NoError(s.t, err)
	require.Equal(s.t, parent, link.ToIssueUID)
}

// interruptedMove leaves a pulled move stored but not applied, as a pull that
// stopped between the two does, then applies a later page that only edits the
// moved issue. That page rehomes the issue, so it must bring along the parent
// link a child already holds for it.
func (s *linkScopeSpoke) interruptedMove() {
	s.t.Helper()
	child, parent := mustUID(s.t), mustUID(s.t)
	s.apply(s.event(child, "issue.created", s.hub.document(child, "")),
		s.event(child, "issue.linked", fmt.Sprintf(`{"issue_uid":%[1]q,"from_uid":%[1]q,"to_uid":%[2]q,"type":"parent"}`, child, parent)))
	_, err := s.store.InsertRemoteEvents(s.t.Context(), s.locals[0].ID, []db.RemoteEvent{s.moveIn(parent)})
	require.NoError(s.t, err)
	s.apply(s.event(parent, "issue.updated", fmt.Sprintf(`{"issue_uid":%q,"title":"edited after the move"}`, parent)))
	s.requireParent(child, parent)
	s.requireFullReplay("interrupted move")
}

// A move, a link change for an issue that has moved, and a pulled page replay
// only the issues they touch. Whatever the order, the hub and a store pulling
// from it must each hold the links a replay of their whole history leaves.
func checkFederationScopedLinksMatchFullReplayAcrossMovesAndPulls(t *testing.T, store db.Storage, backend Backend) error {
	h := newLinkScopeHub(t, store, 3)
	// One store joins both pushed projects; the other joins only the first, so
	// every move between the two takes an issue out of its group or into it.
	spokes := []*linkScopeSpoke{newLinkScopeSpoke(t, h, backend, h.pushed), newLinkScopeSpoke(t, h, backend, h.pushed[:1])}
	for _, spoke := range spokes {
		spoke.pull(50)
		spoke.requireFullReplay("first pull")
		spoke.movedInParent()
		spoke.interruptedMove()
		spoke.claimThenCreate()
	}
	// A relay refuses every move, so relay acceptance never replays one.
	relayedUID := mustUID(t)
	_, err := h.offer(h.offered+1, newRemoteEvent(t, h.relayed, &relayedUID, "issue.moved", "relay-member", h.peer, h.tick(false),
		fmt.Appendf(nil, `{"issue_uid":%q,"from_project_uid":%q,"to_project_uid":%q}`, relayedUID, h.outside.UID, h.relayed.UID)))
	require.ErrorIs(t, err, db.ErrFederationIngestValidation)
	require.ErrorContains(t, err, "issue moves are not supported over relay")
	moves, strays := 0, 0
	const batches = 140
	for batch := range batches {
		step := fmt.Sprintf("batch %d", batch)
		switch roll := h.random.IntN(12); {
		case roll < 3:
			if h.pushMove() {
				moves++
			}
		case roll < 5:
			if h.relocate() {
				moves++
			}
		case roll < 7:
			if h.stray() {
				strays++
			}
		case roll < 8:
			h.write()
		default:
			h.push(1 + h.random.IntN(4))
		}
		// Pulling after every batch gives pages of one batch; pulling less often
		// gives pages that mix a move with what led to it and what followed.
		for _, spoke := range spokes {
			if h.random.IntN(3) > 0 || batch == batches-1 {
				spoke.pull(1 + h.random.IntN(6))
			}
		}
		if batch < batches/2 || batch%4 == 3 || batch == batches-1 {
			h.requireFullReplay(step)
			for _, spoke := range spokes {
				spoke.requireFullReplay(step)
			}
		}
	}
	require.Greater(t, moves, batches/8, "enough moves must be accepted for the comparison to mean anything")
	require.Greater(t, strays, 3, "enough strays must be accepted for the comparison to mean anything")
	// The store that joined every project sees what the hub sees.
	require.False(t, spokes[0].stuck, "the store that joined both projects must accept every page")
	for _, spoke := range spokes {
		if !spoke.stuck {
			require.Greater(t, spoke.pulled, batches/2, "the pulling store must have applied the hub's events")
		}
	}
	return nil
}

// claimThenCreate pulls a move that brings in an issue whose snapshot claims a
// stored child, then the issue's creation, which claims nothing.
func (s *linkScopeSpoke) claimThenCreate() {
	s.t.Helper()
	child, parent := mustUID(s.t), mustUID(s.t)
	s.apply(s.event(child, "issue.created", s.hub.document(child, "")))
	short, err := shortid.Derive(parent, 10)
	require.NoError(s.t, err)
	claim := fmt.Sprintf(`[{"type":"parent","incoming":true,"to_issue_uid":%q,"author":"member"}]`, child)
	s.apply(s.event(parent, "issue.moved", fmt.Sprintf(`{"issue_uid":%q,"from_project_uid":%q,"to_project_uid":%q,"from_short_id":%q,"to_short_id":%q,"snapshot":%s}`,
		parent, s.hub.outside.UID, s.joined[0].UID, short, short, s.hub.document(parent, claim))))
	s.requireParent(child, parent)
	s.requireFullReplay("claim moved in")
	s.apply(s.event(parent, "issue.created", s.hub.document(parent, "")))
	s.requireFullReplay("creation after a claiming move")
}
