package dbtest

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

// checkIssueStatusFanOut covers one issue mapped under several bindings: a
// status change arriving from one binding queues a write on the issue's other
// two-way mappings and never on its origin.
func checkIssueStatusFanOut(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	fixture, err := createIssueFixture(ctx, store, "example-project", "Mapped task", "worker", nil)
	require.NoError(t, err)
	issue := fixture.Issue
	sqlStore := store.(interface {
		QueryRowContext(context.Context, string, ...any) *sql.Row
	})
	type target struct {
		binding db.IssueSyncBinding
		mapping db.ImportMapping
	}
	bind := func(provider, mode string, enabled bool) target {
		binding, err := store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: fixture.Project.ID, Provider: provider, SourceKey: provider + ":example-source", RemoteID: "example-source", DisplayName: "Example tasks", Config: jsontext.Value(`{"status_sync":"` + mode + `"}`), IntervalSeconds: 60})
		require.NoError(t, err)
		if !enabled {
			binding, err = store.DisableIssueSyncBindingByID(ctx, binding.ID)
			require.NoError(t, err)
		}
		mapping, err := store.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: fixture.Project.ID, Source: binding.SourceKey, ExternalID: provider + "-item", ObjectType: "issue", IssueID: &issue.ID})
		require.NoError(t, err)
		return target{binding: binding, mapping: mapping}
	}
	origin := bind("notion", "two-way", true)
	sibling := bind("github", "two-way", true)
	paused := bind("plane", "two-way", false)
	oneWay := bind("todoist", "one-way", true)
	pending := func(tg target) string {
		var uid *string
		require.NoError(t, sqlStore.QueryRowContext(ctx, `SELECT pending_event_uid FROM import_mappings WHERE id=$1`, tg.mapping.ID).Scan(&uid))
		if uid == nil {
			return ""
		}
		return *uid
	}
	base := issue.CreatedAt.Add(time.Minute).UTC()
	claim := func(tg target, at time.Time) db.IssueSyncImportGuard {
		_, claimed, err := store.ClaimIssueSyncBinding(ctx, tg.binding.ID, tg.binding.Provider, at, at.Add(-time.Hour))
		require.NoError(t, err)
		require.True(t, claimed)
		return db.IssueSyncImportGuard{BindingID: tg.binding.ID, Provider: tg.binding.Provider, StartedAt: at}
	}
	writer := store.(db.IssueStatusWriter)
	reader := store.(db.IssueStatusReader)
	done := "done"

	originGuard := claim(origin, base)
	observe := func(at time.Time, status, serviced string) (bool, []db.Event) {
		changed, events, err := writer.ObserveIssueStatus(ctx, db.IssueStatusObservationParams{Guard: originGuard, MappingID: origin.mapping.ID, ExternalID: origin.mapping.ExternalID, IssueUID: issue.UID, Observation: db.IssueStatusObservation{Raw: &done, Version: at}, Status: status, ServicedEventUID: serviced})
		require.NoError(t, err)
		return changed, events
	}
	changed, events := observe(base, "closed", "")
	require.True(t, changed)
	require.Len(t, events, 1)
	inbound := events[0]
	require.Empty(t, pending(origin), "the originating mapping gets no intent, so there is no echo")
	require.Equal(t, inbound.UID, pending(sibling), "a two-way sibling receives the inbound close")
	require.Equal(t, inbound.UID, pending(paused), "a paused two-way sibling keeps the intent")
	require.Empty(t, pending(oneWay), "a one-way sibling receives no intent")
	desired, ok := db.IssueStatusEventDesired(inbound.Type, []byte(inbound.Payload))
	require.True(t, ok)
	require.Equal(t, "closed", desired)

	changed, _ = observe(base.Add(time.Minute), "closed", "")
	require.False(t, changed, "a same-state observation changes nothing")
	require.Empty(t, pending(origin))

	// The sibling's worker sees the inbound event as its pending status write,
	// and its acknowledgement clears only that mapping.
	siblingGuard := claim(sibling, base)
	current, err := reader.IssueStatusMappingByID(ctx, siblingGuard, sibling.mapping.ID)
	require.NoError(t, err)
	require.NotNil(t, current.PendingEvent)
	require.Equal(t, inbound.UID, current.PendingEvent.UID)
	ack := db.IssueStatusObservationParams{Guard: siblingGuard, MappingID: sibling.mapping.ID, ExternalID: sibling.mapping.ExternalID, IssueUID: issue.UID, Observation: db.IssueStatusObservation{Raw: &done, Version: base}, Status: "open", ServicedEventUID: inbound.UID}
	_, _, err = writer.ObserveIssueStatus(ctx, ack)
	require.ErrorIs(t, err, db.ErrImportValidation, "an acknowledgement must match the status the event asks for")
	ack.Status = "closed"
	changed, events, err = writer.ObserveIssueStatus(ctx, ack)
	require.NoError(t, err)
	require.False(t, changed)
	require.Empty(t, events)
	require.Empty(t, pending(sibling))
	require.Equal(t, inbound.UID, pending(paused))
	require.Empty(t, pending(origin), "an acknowledgement creates no intent")

	// A newer local reopen replaces the inbound event on every two-way mapping.
	_, reopened, changed, err := store.ReopenIssue(ctx, issue.ID, "worker")
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, reopened.UID, pending(origin))
	require.Equal(t, reopened.UID, pending(sibling))
	require.Equal(t, reopened.UID, pending(paused))
	require.Empty(t, pending(oneWay))

	// Content imported through the one-way binding closes the issue; the two-way
	// mappings receive that change and the one-way origin does not.
	reopenedIssue, err := store.IssueByID(ctx, issue.ID)
	require.NoError(t, err)
	oneWayGuard := claim(oneWay, base)
	closedAt := reopenedIssue.UpdatedAt.Add(time.Minute).UTC()
	item := db.ImportItem{ExternalID: oneWay.mapping.ExternalID, Title: issue.Title, Body: issue.Body, Author: "todoist-sync", CreatedAt: issue.CreatedAt, UpdatedAt: closedAt, Status: "closed", ClosedReason: &done, ClosedAt: &closedAt}
	_, imported, err := store.ImportBatch(ctx, db.ImportBatchParams{ProjectID: fixture.Project.ID, Source: oneWay.binding.SourceKey, Actor: "todoist-sync", IssueSyncGuard: &oneWayGuard, Items: []db.ImportItem{item}})
	require.NoError(t, err)
	require.Len(t, imported, 1)
	closedIssue, err := store.IssueByID(ctx, issue.ID)
	require.NoError(t, err)
	require.Equal(t, "closed", closedIssue.Status)
	require.Equal(t, imported[0].UID, pending(origin))
	require.Equal(t, imported[0].UID, pending(sibling))
	require.Equal(t, imported[0].UID, pending(paused))
	require.Empty(t, pending(oneWay))

	// One mapping per binding per issue.
	_, err = store.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: fixture.Project.ID, Source: sibling.binding.SourceKey, ExternalID: "github-other-item", ObjectType: "issue", IssueID: &issue.ID})
	require.ErrorIs(t, err, db.ErrImportValidation)
	_, err = store.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: fixture.Project.ID, Source: sibling.binding.SourceKey, ExternalID: sibling.mapping.ExternalID, ObjectType: "issue", IssueID: &issue.ID})
	require.NoError(t, err, "re-saving the issue's own mapping stays allowed")
	return nil
}
