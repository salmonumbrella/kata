package dbtest

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/uid"
)

// RunFederationParentReplay checks replacement and removal across separate
// pushes, including parent-side unlinks with and without a discoverable child.
func RunFederationParentReplay(t *testing.T, open func(*testing.T) db.Storage) {
	t.Run("row-only-link-write-invalidates-coverage", func(t *testing.T) {
		store := open(t)
		ctx := t.Context()
		project, err := store.CreateProject(ctx, "row-only-parent")
		require.NoError(t, err)
		_, err = store.EnableProjectFederation(ctx, project.ID, "worker")
		require.NoError(t, err)
		from, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "first", Author: "worker"})
		require.NoError(t, err)
		to, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "second", Author: "worker"})
		require.NoError(t, err)
		_, err = store.CreateLink(ctx, db.CreateLinkParams{FromIssueID: from.ID, ToIssueID: to.ID, Type: "parent", Author: "worker"})
		require.NoError(t, err)
		origin := mustUID(t)
		event := newRemoteEvent(t, project, &to.UID, "issue.links_changed", "worker", origin, 9_000_000_000_000, []byte(fmt.Sprintf(`{"parent_set_uid":%q}`, from.UID)))
		_, err = store.IngestFederationEvents(ctx, db.FederationIngestParams{ProjectID: project.ID, SpokeInstanceUID: origin, EventFeatures: db.SupportedEventFeatures, Events: []db.FederationIngestEvent{{SourceEventID: 1, Event: event}}})
		require.NoError(t, err)
		_, err = store.ParentOf(ctx, from.ID)
		require.ErrorIs(t, err, db.ErrNotFound)
	})
	for _, tc := range []struct {
		name       string
		baseline   bool
		parentSide bool
		related    bool
	}{
		{name: "child-side"},
		{name: "parent-side-fallback", baseline: true, parentSide: true},
		{name: "parent-side-scoped", parentSide: true, related: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := open(t)
			ctx := t.Context()
			project, err := store.CreateProject(ctx, "parent-replay-"+tc.name)
			require.NoError(t, err)
			enable := func() {
				_, err := store.EnableProjectFederation(ctx, project.ID, "tester")
				require.NoError(t, err)
			}
			if !tc.baseline {
				enable()
			}
			create := func(title string, links ...db.InitialLink) db.Issue {
				issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
					ProjectID: project.ID, Title: title, Author: "tester", Links: links,
				})
				require.NoError(t, err)
				return issue
			}
			old := create("Original parent")
			child := create("Child", db.InitialLink{Type: "parent", ToNumber: old.ID})
			var checkSibling func()
			if tc.baseline {
				other := create("Other child", db.InitialLink{Type: "parent", ToNumber: old.ID})
				enable()
				untouched, err := store.ParentOf(ctx, other.ID)
				require.NoError(t, err)
				checkSibling = func() {
					t.Helper()
					sibling, err := store.ParentOf(ctx, other.ID)
					require.NoError(t, err)
					require.Equal(t, untouched, sibling)
				}
			}
			replacement := create("Replacement")
			origin, err := uid.New()
			require.NoError(t, err)
			const clock = 9_000_000_000_000
			push := func(id int64, event db.RemoteEvent) db.FederationIngestResult {
				result, err := store.IngestFederationEvents(ctx, db.FederationIngestParams{
					ProjectID: project.ID, SpokeInstanceUID: origin, EventFeatures: db.SupportedEventFeatures,
					Events: []db.FederationIngestEvent{{SourceEventID: id, Event: event}},
				})
				require.NoError(t, err)
				return result
			}
			set := newRemoteEvent(t, project, &child.UID, "issue.links_changed", "tester", origin, clock+2,
				[]byte(fmt.Sprintf(`{"parent_set_uid":%q}`, replacement.UID)))
			require.Equal(t, 1, push(1, set).Accepted)
			parent, err := store.ParentOf(ctx, child.ID)
			require.NoError(t, err)
			require.Equal(t, replacement.UID, parent.ToIssueUID)
			subject := child.UID
			payload := fmt.Sprintf(`{"type":"parent","from_uid":%q,"to_uid":%q}`, child.UID, replacement.UID)
			if tc.parentSide {
				subject = replacement.UID
				payload = fmt.Sprintf(`{"type":"parent","from_uid":%q,"to_uid":%q,"link_from_uid":%q,"link_to_uid":%q}`, replacement.UID, child.UID, child.UID, replacement.UID)
			}
			remove := newRemoteEvent(t, project, &subject, "issue.unlinked", "tester", origin, clock+3, []byte(payload))
			if tc.related {
				remove.RelatedIssueUID = &child.UID
				remove.ContentHash = remoteEventHash(t, remove)
			}
			require.Equal(t, 1, push(2, remove).Accepted)
			assertRemoved := func() {
				t.Helper()
				_, err := store.ParentOf(ctx, child.ID)
				require.ErrorIs(t, err, db.ErrNotFound)
				if checkSibling != nil {
					checkSibling()
				}
			}
			assertRemoved()
			late := newRemoteEvent(t, project, &child.UID, "issue.linked", "tester", origin, clock+1,
				[]byte(fmt.Sprintf(`{"type":"parent","from_uid":%q,"to_uid":%q}`, child.UID, old.UID)))
			require.Equal(t, 1, push(3, late).Accepted)
			assertRemoved()
			require.Equal(t, 1, push(3, late).Duplicates)
			assertRemoved()
		})
	}
	t.Run("indexed-path-crosses-unchanged-parents", func(t *testing.T) {
		store := open(t)
		ctx := t.Context()
		project, err := store.CreateProject(ctx, "indexed-parent-chain")
		require.NoError(t, err)
		_, err = store.EnableProjectFederation(ctx, project.ID, "worker")
		require.NoError(t, err)
		create := func(title string, links ...db.InitialLink) db.Issue {
			issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: title, Author: "worker", Links: links})
			require.NoError(t, err)
			return issue
		}
		first := create("first")
		second := create("second", db.InitialLink{Type: "parent", ToNumber: first.ID})
		third := create("third", db.InitialLink{Type: "parent", ToNumber: second.ID})
		require.NoError(t, store.MaterializeFederatedProject(ctx, project.ID))
		origin := mustUID(t)
		event := newRemoteEvent(t, project, &first.UID, "issue.links_changed", "worker", origin, 9_000_000_008_000, []byte(fmt.Sprintf(`{"parent_set_uid":%q}`, third.UID)))
		_, err = store.IngestFederationEvents(ctx, db.FederationIngestParams{ProjectID: project.ID, SpokeInstanceUID: origin, EventFeatures: db.SupportedEventFeatures, Events: []db.FederationIngestEvent{{SourceEventID: 1, Event: event}}})
		require.ErrorIs(t, err, db.ErrParentCycle)
	})
	t.Run("local-endpoint-resolves-pending-cycle", func(t *testing.T) {
		store := open(t)
		ctx := t.Context()
		project, err := store.CreateProject(ctx, "parent-replay-local-endpoint")
		require.NoError(t, err)
		_, err = store.EnableProjectFederation(ctx, project.ID, "tester")
		require.NoError(t, err)
		create := func(id, title string) db.Issue {
			t.Helper()
			issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: project.ID, UID: id, Title: title, Author: "tester",
			})
			require.NoError(t, err)
			return issue
		}
		origin := mustUID(t)
		setParent := func(seq int64, child, parent string) error {
			t.Helper()
			event := newRemoteEvent(t, project, &child, "issue.links_changed", "tester", origin,
				9_000_000_010_000+seq, []byte(fmt.Sprintf(`{"parent_set_uid":%q}`, parent)))
			_, err := store.IngestFederationEvents(ctx, db.FederationIngestParams{
				ProjectID: project.ID, SpokeInstanceUID: origin, EventFeatures: db.SupportedEventFeatures,
				Events: []db.FederationIngestEvent{{SourceEventID: seq, Event: event}},
			})
			return err
		}
		first := create(mustUID(t), "First")
		secondUID := mustUID(t)
		require.NoError(t, setParent(1, first.UID, secondUID))
		_, err = store.ParentOf(ctx, first.ID)
		require.ErrorIs(t, err, db.ErrNotFound)

		// The first parent becomes resolvable outside the next ingest batch.
		second := create(secondUID, "Second")
		require.ErrorIs(t, setParent(2, second.UID, first.UID), db.ErrParentCycle)
		_, err = store.ParentOf(ctx, second.ID)
		require.ErrorIs(t, err, db.ErrNotFound)
	})
}

// BenchmarkFederationParentReplay times a single push after unrelated issue
// creations or link churn. Run with -benchtime=1x for identical touched history.
// The mixed operation also requires non-parent replay.
func BenchmarkFederationParentReplay(b *testing.B, unit string, open func(*testing.B) (db.Storage, func() int64)) {
	for _, history := range []int{100, 5000} {
		for _, scenario := range []string{"creations", "churn", "mixed", "cold"} {
			b.Run(fmt.Sprintf("history=%d/%s", history, scenario), func(b *testing.B) {
				store, reads := open(b)
				ctx := b.Context()
				project, err := store.CreateProject(ctx, "parent-replay")
				require.NoError(b, err)
				_, err = store.EnableProjectFederation(ctx, project.ID, "tester")
				require.NoError(b, err)
				create := func(title string) db.Issue {
					issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: title, Author: "tester"})
					require.NoError(b, err)
					return issue
				}
				child, parent := create("Child"), create("Parent")
				other, peer := create("Other child"), create("Other parent")
				origin, err := uid.New()
				require.NoError(b, err)
				event := func(n int, subject, typ, payload string) db.RemoteEvent {
					id, err := uid.New()
					require.NoError(b, err)
					ev := db.RemoteEvent{
						EventUID: id, OriginInstanceUID: origin, ProjectUID: project.UID, ProjectName: project.Name,
						IssueUID: &subject, Type: typ, Actor: "tester", Payload: []byte(payload),
						HLCPhysicalMS: 9_000_000_000_000 + int64(n), CreatedAt: time.Date(2026, 5, 23, 12, 0, 0, 0, time.UTC),
					}
					ev.ContentHash, err = db.RemoteEventContentHash(ev)
					require.NoError(b, err)
					return ev
				}
				noise := make([]db.RemoteEvent, history)
				payload := fmt.Sprintf(`{"type":"parent","from_uid":%q,"to_uid":%q}`, other.UID, peer.UID)
				for i := range noise {
					if scenario == "creations" {
						id, err := uid.New()
						require.NoError(b, err)
						doc := IssueDocument(b, id, []byte(`{"author":"tester"}`))
						noise[i] = event(i, id, "issue.created", string(doc))
						continue
					}
					// Pairs cancel, leaving the pre-existing link projection up to date.
					noise[i] = event(i, other.UID, []string{"issue.linked", "issue.unlinked"}[i%2], payload)
				}
				inserted, err := store.InsertRemoteEvents(ctx, project.ID, noise)
				require.NoError(b, err)
				require.Len(b, inserted, history)
				require.NotContains(b, inserted, false)
				// A raw page cannot certify projection freshness until materialized.
				if scenario != "cold" {
					require.NoError(b, store.MaterializeFederatedProject(ctx, project.ID))
				}
				typ := "issue.linked"
				payload = fmt.Sprintf(`{"type":"parent","from_uid":%q,"to_uid":%q}`, child.UID, parent.UID)
				if scenario == "mixed" {
					typ = "issue.links_changed"
					payload = fmt.Sprintf(`{"parent_set_uid":%q,"related_added_uids":[%q]}`, parent.UID, peer.UID)
				}
				params := db.FederationIngestParams{ProjectID: project.ID, SpokeInstanceUID: origin, EventFeatures: db.SupportedEventFeatures}
				before := reads()
				b.ReportAllocs()
				b.ResetTimer()
				for i := range b.N {
					b.StopTimer()
					params.Events = []db.FederationIngestEvent{{SourceEventID: int64(i + 1), Event: event(history+i, child.UID, typ, payload)}}
					b.StartTimer()
					result, err := store.IngestFederationEvents(ctx, params)
					b.StopTimer()
					require.NoError(b, err)
					require.Equal(b, 1, result.Accepted)
				}
				b.ReportMetric(float64(reads()-before)/float64(b.N), unit)
				link, err := store.ParentOf(ctx, child.ID)
				require.NoError(b, err)
				require.Equal(b, parent.UID, link.ToIssueUID)
			})
		}
	}
}
