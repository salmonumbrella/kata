package dbtest

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/shortid"
)

// linkScopeHub is a hub whose binding group holds two pushed projects and a
// relayed project with a pinned root key and signed receipts, next to a
// project outside the group. Its seeded history has issues moved in, moved out
// and back, moved between group projects, and an author rewrite.
type linkScopeHub struct {
	t       *testing.T
	store   db.Storage
	random  *rand.Rand
	origin  string
	pushed  []db.Project
	relayed db.Project
	outside db.Project
	peer    string
	offer   func(sequence int64, events ...db.RemoteEvent) (db.RelayAcceptance, error)
	// cycles counts the pushes the hub refused for closing a parent cycle.
	cycles int
	// unlinked counts the hub's own link removals.
	unlinked int
	offered  int64
	clock    int64
	// home maps every issue the group has seen to the project it lives in.
	home map[string]db.Project
	// absent are issue UIDs that links name before the issue arrives.
	absent   []string
	moved    []string
	accepted []db.RemoteEvent
	// former maps a moved issue to the project it left.
	former map[string]db.Project
}

// rawStore reaches the store's own SQL connection.
func rawStore(store db.Storage) interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
} {
	return store.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
		QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	})
}

func (h *linkScopeHub) document(issueUID, links string) string {
	if links != "" {
		links = `,"links":` + links
	}
	return string(IssueDocument(h.t, issueUID, jsontext.Value(`{"title":"history","author":"writer"`+links+`}`)))
}

// record stores one retained event without materializing it, as history that
// arrived before the pushes under test.
func (h *linkScopeHub) record(project db.Project, issueUID, kind, payload string) {
	h.t.Helper()
	h.clock++
	var subject *string
	if issueUID != "" {
		subject = &issueUID
	}
	event := newRemoteEvent(h.t, project, subject, kind, "writer", h.origin, h.clock, jsontext.Value(payload))
	_, err := rawStore(h.store).ExecContext(h.t.Context(), `INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash,created_at)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`, event.EventUID, h.origin, project.ID, project.Name, subject, kind, event.Actor, payload, h.clock, event.HLCCounter, event.ContentHash, event.CreatedAt.Format(db.EventTimestampFormat))
	require.NoError(h.t, err)
}

func (h *linkScopeHub) recordMove(issueUID string, from, to db.Project, links string) {
	h.t.Helper()
	short, err := shortid.Derive(issueUID, 10)
	require.NoError(h.t, err)
	h.record(to, issueUID, "issue.moved", fmt.Sprintf(`{"issue_uid":%q,"from_project_uid":%q,"to_project_uid":%q,"from_short_id":%q,"to_short_id":%q,"snapshot":%s}`,
		issueUID, from.UID, to.UID, short, short, h.document(issueUID, links)))
}

func newLinkScopeHub(t *testing.T, store db.Storage, seed uint64) *linkScopeHub {
	t.Helper()
	ctx := t.Context()
	//nolint:gosec // A fixed seed makes the batches repeatable; they are not used for security.
	h := &linkScopeHub{t: t, store: store, random: rand.New(rand.NewPCG(66, seed)), origin: mustUID(t), clock: 9_000_000_000_000, home: map[string]db.Project{}, former: map[string]db.Project{}}
	for _, name := range []string{"hub-project", "second-hub-project"} {
		project, err := store.CreateProject(ctx, name)
		require.NoError(t, err)
		_, err = store.EnableProjectFederation(ctx, project.ID, "tester")
		require.NoError(t, err)
		h.pushed = append(h.pushed, project)
	}
	var err error
	h.outside, err = store.CreateProject(ctx, "outside-project")
	require.NoError(t, err)
	h.relayed, h.peer, h.offer = relayOffers(t, store, "relay-project")
	first, second := h.pushed[0], h.pushed[1]
	var previous string
	for i := range 12 {
		project := h.pushed[i%2]
		issueUID := mustUID(t)
		links := ""
		switch {
		case previous != "" && i%3 == 0:
			links = fmt.Sprintf(`[{"type":"blocks","to_issue_uid":%q,"author":"writer"}]`, previous)
		case previous != "" && i%3 == 1:
			links = fmt.Sprintf(`[{"type":"parent","incoming":true,"to_issue_uid":%q,"author":"writer"}]`, previous)
		}
		h.record(project, issueUID, "issue.created", h.document(issueUID, links))
		h.home[issueUID], previous = project, issueUID
	}
	late := mustUID(t)
	h.absent = append(h.absent, late, mustUID(t), mustUID(t))
	blocks := fmt.Sprintf(`[{"type":"blocks","to_issue_uid":%q,"author":"original"}]`, late)
	// Moved in with no earlier history, moved out and back, returned after a
	// snapshot recorded elsewhere, and moved between two group projects.
	arrived, back, returned, across := mustUID(t), mustUID(t), mustUID(t), mustUID(t)
	h.recordMove(arrived, h.outside, first, blocks)
	h.record(first, back, "issue.created", h.document(back, "[]"))
	h.recordMove(back, first, h.outside, "")
	h.recordMove(back, h.outside, first, blocks)
	h.record(first, returned, "issue.created", h.document(returned, blocks))
	h.recordMove(returned, first, h.outside, "")
	h.record(h.outside, returned, "issue.snapshot", h.document(returned, "[]"))
	h.recordMove(returned, h.outside, first, blocks)
	h.record(first, across, "issue.created", h.document(across, fmt.Sprintf(`[{"type":"related","to_issue_uid":%q,"author":"writer"}]`, previous)))
	h.recordMove(across, first, second, fmt.Sprintf(`[{"type":"related","to_issue_uid":%q,"author":"writer"}]`, previous))
	for _, issueUID := range []string{arrived, back, returned} {
		h.home[issueUID] = first
	}
	h.home[across] = second
	h.moved = []string{arrived, back, returned, across}
	outsider := mustUID(t)
	h.record(h.outside, outsider, "issue.created", h.document(outsider, ""))
	h.absent = append(h.absent, outsider)
	h.record(first, "", "project.author_rewritten", `{"from":"writer","to":"editor"}`)
	for _, project := range h.pushed {
		require.NoError(t, store.MaterializeFederatedProject(ctx, project.ID))
	}
	for range 4 {
		issueUID := mustUID(t)
		require.True(t, h.relay(newRemoteEvent(t, h.relayed, &issueUID, "issue.created", "relay-member", h.peer, h.tick(false), issueCreationPayload(issueUID, "relay-member"))))
		h.home[issueUID] = h.relayed
	}
	return h
}

// tick returns the next event clock. A late clock lands inside or before the
// history already stored, so the event sorts ahead of events the hub holds.
func (h *linkScopeHub) tick(late bool) int64 {
	h.clock += 10
	if late {
		return h.clock - 1 - h.random.Int64N(400)
	}
	return h.clock + h.random.Int64N(10)
}

// relay offers one event from the relay peer. A refused offer, such as a link
// from an issue to itself, leaves the sequence free for the next one.
func (h *linkScopeHub) relay(event db.RemoteEvent) bool {
	h.t.Helper()
	if _, err := h.offer(h.offered+1, event); err != nil {
		require.ErrorIs(h.t, err, db.ErrFederationIngestValidation, "relay %s", event.Type)
		return false
	}
	h.offered++
	h.accepted = append(h.accepted, event)
	return true
}

func (h *linkScopeHub) pick(uids []string) string { return uids[h.random.IntN(len(uids))] }

func (h *linkScopeHub) issuesIn(project db.Project) []string {
	uids := make([]string, 0, len(h.home))
	for issueUID, home := range h.home {
		if home.ID == project.ID {
			uids = append(uids, issueUID)
		}
	}
	// Map order is random; the fixed seed must pick the same issue each run.
	sortStrings(uids)
	return uids
}

// peerFor picks the other end of a link: mostly an issue of the group, in any
// of its projects, and sometimes one that has not arrived or lives outside.
func (h *linkScopeHub) peerFor(project db.Project) string {
	switch roll := h.random.IntN(10); {
	case roll < 2:
		return h.pick(h.absent)
	case (roll < 5 || project.ID == h.relayed.ID) && len(h.issuesIn(project)) > 0:
		// A relay refuses a link whose other end it knows in another project.
		return h.pick(h.issuesIn(project))
	default:
		all := make([]string, 0, len(h.home))
		for issueUID := range h.home {
			all = append(all, issueUID)
		}
		sortStrings(all)
		return h.pick(all)
	}
}

func sortStrings(values []string) {
	for i := 1; i < len(values); i++ {
		for j := i; j > 0 && values[j] < values[j-1]; j-- {
			values[j], values[j-1] = values[j-1], values[j]
		}
	}
}

// event builds one random event for project. It returns the issue the event
// would create, if any.
func (h *linkScopeHub) event(project db.Project, actor, origin string, parents bool) (db.RemoteEvent, string) {
	h.t.Helper()
	subject, peer := h.pick(h.issuesIn(project)), h.peerFor(project)
	types := []string{"related", "blocks"}
	if parents {
		types = append(types, "parent", "parent")
	}
	typ := h.pick(types)
	clock := h.tick(h.random.IntN(4) == 0)
	marshal := func(fields map[string]any) jsontext.Value {
		raw, err := json.Marshal(fields, json.Deterministic(true))
		require.NoError(h.t, err)
		return raw
	}
	build := func(kind string, payload jsontext.Value) db.RemoteEvent {
		return newRemoteEvent(h.t, project, &subject, kind, actor, origin, clock, payload)
	}
	switch roll := h.random.IntN(20); {
	case roll < 6:
		from, to := subject, peer
		if h.random.IntN(4) == 0 {
			// Filed under the far end of the link.
			from, to = peer, subject
		}
		return build("issue.linked", marshal(map[string]any{"issue_uid": subject, "from_uid": from, "to_uid": to, "type": typ})), ""
	case roll < 9:
		return build("issue.unlinked", marshal(map[string]any{"issue_uid": subject, "from_uid": subject, "to_uid": peer, "link_from_uid": subject, "link_to_uid": peer, "type": typ})), ""
	case roll < 14:
		fields := map[string]any{"issue_uid": subject}
		keys := []string{"related_added_uids", "related_removed_uids", "blocks_added_uids", "blocks_removed_uids", "blocked_by_added_uids", "blocked_by_removed_uids"}
		for range 1 + h.random.IntN(2) {
			fields[h.pick(keys)] = []string{h.peerFor(project)}
		}
		if parents {
			switch h.random.IntN(3) {
			case 0:
				fields["parent_set_uid"] = peer
			case 1:
				fields["parent_removed_uid"] = peer
			}
		}
		return build("issue.links_changed", marshal(fields)), ""
	case roll < 17:
		// An arriving issue, often one that stored links already name, that
		// claims a child and links onward; or a fresh snapshot of a known one.
		kind := "issue.created"
		switch h.random.IntN(3) {
		case 0:
			kind = "issue.snapshot"
		case 1:
			if len(h.absent) > 1 {
				subject = h.absent[0]
				break
			}
			fallthrough
		default:
			subject = mustUID(h.t)
		}
		links := []map[string]any{{"type": h.pick([]string{"related", "blocks"}), "to_issue_uid": peer, "author": actor}}
		if parents && h.random.IntN(2) == 0 {
			links = append(links, map[string]any{"type": "parent", "incoming": true, "to_issue_uid": h.pick(h.issuesIn(project)), "author": actor})
		}
		raw := marshal(map[string]any{"title": "arrival", "author": actor, "links": links})
		if kind == "issue.snapshot" {
			return build(kind, IssueDocument(h.t, subject, raw)), ""
		}
		return build(kind, IssueDocument(h.t, subject, raw)), subject
	case roll < 18:
		return build("issue.soft_deleted", marshal(map[string]any{"issue_uid": subject, "deleted_at": "2026-05-23T12:00:00.000Z"})), ""
	case roll < 19:
		return build("issue.restored", marshal(map[string]any{"issue_uid": subject, "restored_at": "2026-05-23T12:00:00.000Z"})), ""
	default:
		return build("issue.updated", marshal(map[string]any{"issue_uid": subject, "title": fmt.Sprintf("edited %d", clock)})), ""
	}
}

func (h *linkScopeHub) arrived(issueUID string, project db.Project) {
	if issueUID == "" {
		return
	}
	h.home[issueUID] = project
	for i, absent := range h.absent {
		if absent == issueUID {
			h.absent = append(h.absent[:i], h.absent[i+1:]...)
			break
		}
	}
}

// push sends a batch to one pushed project. A batch the hub refuses, such as
// one that closes a parent cycle, must leave nothing behind.
func (h *linkScopeHub) push(size int) bool {
	h.t.Helper()
	project := h.pushed[h.random.IntN(len(h.pushed))]
	if len(h.issuesIn(project)) == 0 {
		// Moves have emptied the project, so no event can name one of its issues.
		return false
	}
	var events []db.FederationIngestEvent
	arrivals := map[string]db.Project{}
	for i := range size {
		if len(h.accepted) > 0 && h.random.IntN(12) == 0 {
			// A repeated delivery of an event the hub already holds.
			if repeat := h.accepted[h.random.IntN(len(h.accepted))]; repeat.ProjectUID == project.UID {
				events = append(events, db.FederationIngestEvent{SourceEventID: h.clock + int64(i), Event: repeat})
				continue
			}
		}
		event, created := h.event(project, "member", h.origin, true)
		if created != "" {
			arrivals[created] = project
		}
		events = append(events, db.FederationIngestEvent{SourceEventID: h.clock + int64(i), Event: event})
	}
	_, err := h.store.IngestFederationEvents(h.t.Context(), db.FederationIngestParams{ProjectID: project.ID, SpokeInstanceUID: h.origin, EventFeatures: db.SupportedEventFeatures, Events: events})
	if err != nil {
		require.ErrorIs(h.t, err, db.ErrFederationIngestValidation)
		if errors.Is(err, db.ErrParentCycle) {
			h.cycles++
		}
		// No pushed event makes a hub replay its whole group, so the refusal
		// itself cannot be put to a full replay; the parent rule scenario pins
		// which pushes are refused. What the refusal left behind can be.
		h.requireFullReplay("refused push")
		return false
	}
	for _, in := range events {
		h.accepted = append(h.accepted, in.Event)
	}
	for issueUID, home := range arrivals {
		h.arrived(issueUID, home)
	}
	return true
}

// write changes the hub's own data the way its users do every day: it edits a
// moved issue, then links two issues of one project, makes one the parent of
// the other, or removes a link.
func (h *linkScopeHub) write() {
	h.t.Helper()
	ctx := h.t.Context()
	moved, err := h.store.IssueByUID(ctx, h.pick(h.moved), db.IncludeDeletedNo)
	if err == nil {
		title := fmt.Sprintf("edited on the hub %d", h.clock)
		_, _, _, err = h.store.EditIssue(ctx, db.EditIssueParams{IssueID: moved.ID, Title: &title, Actor: "tester"})
		require.NoError(h.t, err)
	}
	project := h.pushed[h.random.IntN(len(h.pushed))]
	uids := h.issuesIn(project)
	from, err := h.store.IssueByUID(ctx, h.pick(uids), db.IncludeDeletedNo)
	if err != nil {
		return
	}
	to, err := h.store.IssueByUID(ctx, h.pick(uids), db.IncludeDeletedNo)
	if err != nil || to.ID == from.ID {
		return
	}
	params := db.LinkEventParams{EventType: "issue.linked", EventIssueID: from.ID, FromShortID: from.ShortID, FromUID: from.UID, ToShortID: to.ShortID, ToUID: to.UID, Actor: "tester"}
	// A purge is left out: it removes events, so a full replay after it can
	// bring back a parent that the purged issue had replaced, whether or not a
	// push follows. That difference belongs to purge, not to pushes.
	switch roll := h.random.IntN(7); {
	case roll < 3:
		// A link the two issues already have is refused; either outcome is fine.
		_, _, _ = h.store.CreateLinkAndEvent(ctx, db.CreateLinkParams{FromIssueID: from.ID, ToIssueID: to.ID, Type: "related", Author: "tester"}, params)
	case roll < 5:
		// A child that has a parent already, or a cycle, is refused.
		if _, _, err := h.store.CreateLinkAndEvent(ctx, db.CreateLinkParams{FromIssueID: from.ID, ToIssueID: to.ID, Type: "parent", Author: "tester"}, params); err == nil {
			h.t.Logf("hub made %s the parent of %s", to.UID, from.UID)
		}
	default:
		links, err := h.store.LinksByIssue(ctx, from.ID)
		require.NoError(h.t, err)
		for _, link := range links {
			if link.FromIssueID != from.ID {
				continue
			}
			peer, err := h.store.IssueByUID(ctx, link.ToIssueUID, db.IncludeDeletedNo)
			if err != nil {
				continue
			}
			params.EventType, params.ToShortID, params.ToUID = "issue.unlinked", peer.ShortID, peer.UID
			_, err = h.store.DeleteLinkAndEvent(ctx, link, params)
			require.NoError(h.t, err)
			h.t.Logf("hub removed %s link %s to %s", link.Type, from.UID, peer.UID)
			h.unlinked++
			break
		}
	}
}

// storedLinks lists every link row of the store.
func storedLinks(t *testing.T, store db.Storage) []string {
	t.Helper()
	rows, err := rawStore(store).QueryContext(t.Context(), `SELECT f.uid, t.uid, l.type, l.author, CAST(l.created_at AS TEXT)
 FROM links l JOIN issues f ON f.id=l.from_issue_id JOIN issues t ON t.id=l.to_issue_id ORDER BY f.uid, t.uid, l.type`)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var links []string
	for rows.Next() {
		var from, to, typ, author, created string
		require.NoError(t, rows.Scan(&from, &to, &typ, &author, &created))
		links = append(links, strings.Join([]string{from, to, typ, author, created}, " "))
	}
	require.NoError(t, rows.Err())
	return links
}

// requireLinksMatchFullReplay rebuilds every given project from its whole
// history and requires the links the store held to be the links the rebuild
// leaves.
func requireLinksMatchFullReplay(t *testing.T, store db.Storage, projects []db.Project, step string) {
	t.Helper()
	scoped := storedLinks(t, store)
	for _, project := range projects {
		require.NoError(t, store.MaterializeFederatedProject(t.Context(), project.ID), "%s: full replay of %s", step, project.Name)
	}
	require.Equal(t, storedLinks(t, store), scoped, "%s: links differ from the full replay", step)
}

func (h *linkScopeHub) requireFullReplay(step string) {
	h.t.Helper()
	requireLinksMatchFullReplay(h.t, h.store, append([]db.Project{h.relayed}, h.pushed...), step)
}

// lateParent pushes a child's parent link before the parent itself, then the
// parent. The parent's arrival is the push that makes the link storable, and
// it names the child only through the child's earlier event.
func (h *linkScopeHub) lateParent() {
	h.t.Helper()
	project := h.pushed[0]
	child, parent := h.pick(h.issuesIn(project)), mustUID(h.t)
	send := func(issueUID, kind string, payload jsontext.Value) {
		h.t.Helper()
		event := newRemoteEvent(h.t, project, &issueUID, kind, "member", h.origin, h.tick(false), payload)
		result, err := h.store.IngestFederationEvents(h.t.Context(), db.FederationIngestParams{ProjectID: project.ID, SpokeInstanceUID: h.origin, EventFeatures: db.SupportedEventFeatures, Events: []db.FederationIngestEvent{{SourceEventID: h.clock, Event: event}}})
		require.NoError(h.t, err)
		require.EqualValues(h.t, 1, result.Accepted)
	}
	send(child, "issue.linked", jsontext.Value(fmt.Sprintf(`{"issue_uid":%[1]q,"from_uid":%[1]q,"to_uid":%[2]q,"type":"parent"}`, child, parent)))
	h.requireFullReplay("parent link before its parent")
	send(parent, "issue.created", IssueDocument(h.t, parent, jsontext.Value(`{"title":"late parent","author":"member"}`)))
	h.home[parent] = project
	stored, err := h.store.IssueByUID(h.t.Context(), child, db.IncludeDeletedNo)
	require.NoError(h.t, err)
	link, err := h.store.ParentOf(h.t.Context(), stored.ID)
	require.NoError(h.t, err)
	require.Equal(h.t, parent, link.ToIssueUID)
	h.requireFullReplay("late parent")
}

// A link push replays only the issues its links touch. Whatever the batches
// are, and in whatever order their events sort, they must leave the links a
// replay of the group's whole history leaves.
func checkFederationScopedLinksMatchFullReplay(t *testing.T, store db.Storage) error {
	h := newLinkScopeHub(t, store, 2)
	h.requireFullReplay("seeded history")
	h.lateParent()
	accepted := 0
	const batches = 120
	for batch := range batches {
		step := fmt.Sprintf("batch %d", batch)
		switch h.random.IntN(10) {
		case 0:
			event, created := h.event(h.relayed, "relay-member", h.peer, true)
			if h.relay(event) {
				h.arrived(created, h.relayed)
				accepted++
			}
		case 1:
			h.write()
		default:
			if h.push(1 + h.random.IntN(4)) {
				accepted++
			}
		}
		// Comparing after every batch finds the batch that diverged; comparing
		// every fourth batch lets scoped pushes build on each other first.
		if batch < batches/2 || batch%4 == 3 || batch == batches-1 {
			h.requireFullReplay(step)
		}
	}
	require.Greater(t, accepted, batches/3, "enough batches must be accepted for the comparison to mean anything")
	require.Positive(t, h.cycles, "some push must be refused for closing a parent cycle through stored links")
	require.Positive(t, h.unlinked, "the hub must remove some link of its own")
	return nil
}

// A pushed parent link is checked against the parent links the hub already
// stores, which the batch does not carry: it must not close a cycle through
// them, and no issue may end up with db.MaxParentDepth or more ancestors.
func checkFederationScopedParentRule(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "hub-project")
	require.NoError(t, err)
	_, err = store.EnableProjectFederation(ctx, project.ID, "tester")
	require.NoError(t, err)
	origin, clock := mustUID(t), int64(9_000_000_000_000)
	event := func(issueUID, kind string, payload jsontext.Value) db.FederationIngestEvent {
		clock++
		return db.FederationIngestEvent{SourceEventID: clock, Event: newRemoteEvent(t, project, &issueUID, kind, "member", origin, clock, payload)}
	}
	created := func(issueUID string) db.FederationIngestEvent {
		return event(issueUID, "issue.created", IssueDocument(t, issueUID, jsontext.Value(`{"title":"chain","author":"member"}`)))
	}
	childOf := func(child, parent string) db.FederationIngestEvent {
		return event(child, "issue.linked", jsontext.Value(fmt.Sprintf(`{"issue_uid":%[1]q,"from_uid":%[1]q,"to_uid":%[2]q,"type":"parent"}`, child, parent)))
	}
	push := func(events ...db.FederationIngestEvent) error {
		_, err := store.IngestFederationEvents(ctx, db.FederationIngestParams{ProjectID: project.ID, SpokeInstanceUID: origin, EventFeatures: db.SupportedEventFeatures, Events: events})
		return err
	}
	parentOf := func(child string) string {
		t.Helper()
		issue, err := store.IssueByUID(ctx, child, db.IncludeDeletedNo)
		require.NoError(t, err)
		link, err := store.ParentOf(ctx, issue.ID)
		if errors.Is(err, db.ErrNotFound) {
			return ""
		}
		require.NoError(t, err)
		return link.ToIssueUID
	}

	// Each link of the loop arrives in its own push.
	a, b, c := mustUID(t), mustUID(t), mustUID(t)
	require.NoError(t, push(created(a), created(b), created(c)))
	require.NoError(t, push(childOf(a, b)))
	require.NoError(t, push(childOf(b, c)))
	err = push(childOf(c, a))
	require.ErrorIs(t, err, db.ErrFederationIngestValidation)
	require.ErrorIs(t, err, db.ErrParentCycle)
	assert.Empty(t, parentOf(c), "a refused push leaves no parent link")
	assert.Equal(t, c, parentOf(b))

	// chain[0] is the root; the last issue has db.MaxParentDepth-1 ancestors,
	// the most the rule allows.
	chain := make([]string, db.MaxParentDepth)
	for i := range chain {
		chain[i] = mustUID(t)
	}
	const perPush = 128
	for start := 0; start < len(chain); start += perPush {
		var events []db.FederationIngestEvent
		for i := start; i < min(start+perPush, len(chain)); i++ {
			events = append(events, created(chain[i]))
			if i > 0 {
				events = append(events, childOf(chain[i], chain[i-1]))
			}
		}
		require.NoError(t, push(events...), "chain from %d", start)
	}
	deepest := chain[len(chain)-1]
	assert.Equal(t, chain[len(chain)-2], parentOf(deepest))

	// One more level below the deepest issue: found walking up its stored chain.
	below := mustUID(t)
	err = push(created(below), childOf(below, deepest))
	require.ErrorIs(t, err, db.ErrFederationIngestValidation)
	require.NotErrorIs(t, err, db.ErrParentCycle)
	_, err = store.IssueByUID(ctx, below, db.IncludeDeletedNo)
	require.ErrorIs(t, err, db.ErrNotFound, "a refused push leaves no issue")

	// One more level above the root: found walking down to its stored descendants.
	above := mustUID(t)
	err = push(created(above), childOf(chain[0], above))
	require.ErrorIs(t, err, db.ErrFederationIngestValidation)
	require.NotErrorIs(t, err, db.ErrParentCycle)
	assert.Empty(t, parentOf(chain[0]))

	// A sibling of the deepest issue stays within the limit.
	sibling := mustUID(t)
	require.NoError(t, push(created(sibling), childOf(sibling, chain[len(chain)-2])))
	assert.Equal(t, chain[len(chain)-2], parentOf(sibling))
	return nil
}
