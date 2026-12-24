package dbtest

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/shortid"
)

// FederationLinkHistory is a project seeded by SeedFederationLinkHistory.
type FederationLinkHistory struct {
	Project db.Project
	// Second is an empty project of the same group, for moves out of Project.
	Second db.Project
	// Origin is the spoke instance the history came from.
	Origin string
	// Issues are the project's issue UIDs in creation order.
	Issues []string
	// Clock is later than every stored event.
	Clock int64
}

// SeedFederationLinkHistory stores a hub project of the given size and
// materializes it. Every issue has a creation and edits; many link to an
// earlier issue or take one as a parent, some arrive by a move from a project
// outside the group, and the project's authors are rewritten once. A relayed
// project beside it holds one signed creation per issue. Store cost tests grow
// the size to show what a push does not read.
func SeedFederationLinkHistory(t *testing.T, store db.Storage, issues int) FederationLinkHistory {
	t.Helper()
	return seedFederationLinkHistory(t, store, issues, func(project db.Project) {
		_, err := store.EnableProjectFederation(t.Context(), project.ID, "tester")
		require.NoError(t, err)
	})
}

// SeedFederationSpokeLinkHistory stores the history SeedFederationLinkHistory
// does on a computer that pulls its projects from a hub.
func SeedFederationSpokeLinkHistory(t *testing.T, store db.Storage, issues int) FederationLinkHistory {
	t.Helper()
	return seedFederationLinkHistory(t, store, issues, func(project db.Project) {
		_, err := store.UpsertFederationBinding(t.Context(), db.FederationBinding{
			ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
			HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true, PushEnabled: true, Actor: "tester",
		})
		require.NoError(t, err)
	})
}

func seedFederationLinkHistory(t *testing.T, store db.Storage, issues int, bind func(db.Project)) FederationLinkHistory {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "hub-project")
	require.NoError(t, err)
	second, err := store.CreateProject(ctx, "second-hub-project")
	require.NoError(t, err)
	bind(project)
	bind(second)
	outside, err := store.CreateProject(ctx, "outside-project")
	require.NoError(t, err)
	h := FederationLinkHistory{Project: project, Second: second, Origin: mustUID(t), Clock: 9_000_000_000_000}
	tx, err := store.(interface {
		BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error)
	}).BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	insert, err := tx.PrepareContext(ctx, `INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash,created_at)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`)
	require.NoError(t, err)
	record := func(in db.Project, issueUID, kind, payload string) {
		t.Helper()
		h.Clock++
		var subject *string
		if issueUID != "" {
			subject = &issueUID
		}
		event := newRemoteEvent(t, in, subject, kind, "writer", h.Origin, h.Clock, jsontext.Value(payload))
		_, err := insert.ExecContext(ctx, event.EventUID, h.Origin, in.ID, in.Name, subject, kind, event.Actor, payload, h.Clock, event.HLCCounter, event.ContentHash, event.CreatedAt.Format(db.EventTimestampFormat))
		require.NoError(t, err)
	}
	document := func(issueUID, links string) string {
		return string(IssueDocument(t, issueUID, jsontext.Value(`{"title":"history","body":"retained text","author":"writer","links":`+links+`}`)))
	}
	for n := range issues {
		issueUID := mustUID(t)
		links := "[]"
		if n > 0 && n%4 == 0 {
			links = fmt.Sprintf(`[{"type":"blocks","to_issue_uid":%q,"author":"writer"}]`, h.Issues[n/2])
		}
		if n > 0 && n%10 == 0 {
			short, err := shortid.Derive(issueUID, 10)
			require.NoError(t, err)
			record(outside, issueUID, "issue.created", document(issueUID, "[]"))
			record(project, issueUID, "issue.moved", fmt.Sprintf(`{"issue_uid":%q,"from_project_uid":%q,"to_project_uid":%q,"from_short_id":%q,"to_short_id":%q,"snapshot":%s}`,
				issueUID, outside.UID, project.UID, short, short, document(issueUID, links)))
		} else {
			record(project, issueUID, "issue.created", document(issueUID, links))
		}
		for edit := range 3 {
			record(project, issueUID, "issue.updated", fmt.Sprintf(`{"issue_uid":%q,"title":"edit %d"}`, issueUID, edit))
		}
		if n > 0 && n%3 == 0 {
			record(project, issueUID, "issue.linked", fmt.Sprintf(`{"issue_uid":%[1]q,"from_uid":%[1]q,"to_uid":%[2]q,"type":"related"}`, issueUID, h.Issues[n-1]))
		}
		if n > 0 && n%5 == 0 {
			// The parent is an earlier issue, so chains never loop.
			record(project, issueUID, "issue.links_changed", fmt.Sprintf(`{"issue_uid":%q,"parent_set_uid":%q}`, issueUID, h.Issues[n/3]))
		}
		h.Issues = append(h.Issues, issueUID)
	}
	record(project, "", "project.author_rewritten", `{"from":"writer","to":"editor"}`)
	require.NoError(t, insert.Close())
	require.NoError(t, tx.Commit())
	require.NoError(t, store.MaterializeFederatedProject(ctx, project.ID))
	// A relayed project in the same group: its signed receipts grow with the
	// history too, and a link push must not read them all.
	relayed, peer, offer := relayOffers(t, store, "relay-project")
	receipts := make([]db.RemoteEvent, issues)
	for n := range receipts {
		issueUID := mustUID(t)
		h.Clock++
		receipts[n] = newRemoteEvent(t, relayed, &issueUID, "issue.created", "relay-member", peer, h.Clock, issueCreationPayload(issueUID, "relay-member"))
	}
	// One relay batch holds at most 1024 envelopes.
	for sent := 0; sent < len(receipts); sent += 500 {
		_, err := offer(int64(sent+1), receipts[sent:min(sent+500, len(receipts))]...)
		require.NoError(t, err)
	}
	h.Clock += 100
	return h
}

// LinkEvent returns a new link between two of the project's issues.
func (h *FederationLinkHistory) LinkEvent(t *testing.T, from, to string) db.RemoteEvent {
	t.Helper()
	return h.event(t, h.Project, from, "issue.linked", fmt.Sprintf(`{"issue_uid":%[1]q,"from_uid":%[1]q,"to_uid":%[2]q,"type":"blocks"}`, from, to))
}

// EditEvent returns a new title edit of one of the project's issues. It
// changes no link, so it is the cost a link change is measured against.
func (h *FederationLinkHistory) EditEvent(t *testing.T, issueUID string) db.RemoteEvent {
	t.Helper()
	return h.event(t, h.Project, issueUID, "issue.updated", fmt.Sprintf(`{"issue_uid":%q,"title":"pushed edit"}`, issueUID))
}

// MoveEvent returns a move of one of the project's issues into Second. Its
// snapshot links the issue to peer.
func (h *FederationLinkHistory) MoveEvent(t *testing.T, issueUID, peer string) db.RemoteEvent {
	t.Helper()
	short, err := shortid.Derive(issueUID, 10)
	require.NoError(t, err)
	snapshot := IssueDocument(t, issueUID, jsontext.Value(fmt.Sprintf(`{"title":"moved","author":"member","links":[{"type":"blocks","to_issue_uid":%q,"author":"member"}]}`, peer)))
	return h.event(t, h.Second, issueUID, "issue.moved", fmt.Sprintf(`{"issue_uid":%q,"from_project_uid":%q,"to_project_uid":%q,"from_short_id":%q,"to_short_id":%q,"snapshot":%s}`,
		issueUID, h.Project.UID, h.Second.UID, short, short, snapshot))
}

// Push wraps one event as a push to the project the event is filed under.
func (h *FederationLinkHistory) Push(event db.RemoteEvent) db.FederationIngestParams {
	project := h.Project
	if event.ProjectUID == h.Second.UID {
		project = h.Second
	}
	return db.FederationIngestParams{ProjectID: project.ID, SpokeInstanceUID: h.Origin, EventFeatures: db.SupportedEventFeatures, Events: []db.FederationIngestEvent{{SourceEventID: h.Clock, Event: event}}}
}

func (h *FederationLinkHistory) event(t *testing.T, project db.Project, issueUID, kind, payload string) db.RemoteEvent {
	t.Helper()
	h.Clock++
	return newRemoteEvent(t, project, &issueUID, kind, "member", h.Origin, h.Clock, jsontext.Value(payload))
}
