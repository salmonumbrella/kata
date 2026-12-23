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

func checkFederationVerify(t *testing.T, s db.Storage) error {
	for _, role := range []string{"hub", "spoke"} {
		t.Run(role, func(t *testing.T) {
			ctx := t.Context()
			p, err := s.CreateProject(ctx, role)
			require.NoError(t, err)
			q, err := s.CreateProject(ctx, role+"-other")
			require.NoError(t, err)
			sqlStore := s.(interface {
				BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error)
				ExecContext(context.Context, string, ...any) (sql.Result, error)
			})
			verify := func(t *testing.T, repair bool, want ...db.FederationDrift) {
				t.Helper()
				capture, resets := db.WithFederationMoveResetCapture(t.Context())
				got, err := s.VerifyFederatedProject(capture, p.ID, repair)
				require.NoError(t, err)
				require.ElementsMatch(t, want, got.Drift)
				require.Equal(t, repair && len(want) > 0, got.Repaired)
				if got.Repaired {
					require.Len(t, resets.Resets, 2)
				} else {
					require.Empty(t, resets.Resets)
				}
			}
			var original db.Link
			if role == "hub" {
				x, y := createCursorIssue(ctx, t, s, p.ID, "first"), createCursorIssue(ctx, t, s, p.ID, "second")
				original, err = s.CreateLink(ctx, db.CreateLinkParams{FromIssueID: x.ID, ToIssueID: y.ID, Type: "parent", Author: "actor"})
				require.NoError(t, err)
				for _, project := range []db.Project{p, q} {
					_, err = s.EnableProjectFederation(ctx, project.ID, "actor")
					require.NoError(t, err)
				}
			} else {
				bindRejoinSpokes(t, s, p, q)
			}
			requireRejoinMove(t, s, createHubIssue(t, s, p), p, q, nil)
			a, b := createHubIssue(t, s, p), createHubIssue(t, s, q)
			// Replay leaves occurrence keys untouched. Simulate a change to test the comparison boundary.
			t.Run("unchecked occurrence key", func(t *testing.T) {
				tx, err := sqlStore.BeginTx(ctx, nil)
				require.NoError(t, err)
				defer func() { require.NoError(t, tx.Rollback()) }()
				group := func(context.Context, *sql.Tx, db.FederationBinding) ([]int64, error) { return nil, nil }
				got, err := db.VerifyFederationTx(ctx, tx, false, group, func(before db.BeforeFederationRebuild) error {
					if err := before(db.FederationBinding{ProjectID: p.ID}, nil); err != nil {
						return err
					}
					_, err := tx.ExecContext(ctx, "UPDATE issues SET occurrence_key='2027-01-02' WHERE id=$1", a.ID)
					return err
				}, nil)
				require.ErrorIs(t, err, db.ErrVerificationRollback)
				require.Empty(t, got.Drift)
			})
			patch := map[string]jsontext.Value{"z": jsontext.Value("1"), "a": jsontext.Value("2")}
			_, err = s.PatchProjectMetadata(ctx, db.PatchProjectMetadataIn{ProjectID: p.ID, Actor: "actor", Patch: patch})
			require.NoError(t, err)
			_, err = s.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{IssueID: a.ID, Actor: "actor", Patch: patch})
			require.NoError(t, err)
			c, _, err := s.CreateComment(ctx, db.CreateCommentParams{IssueID: a.ID, Author: "actor", Body: "root"})
			require.NoError(t, err)
			reply, _, err := s.CreateComment(ctx, db.CreateCommentParams{IssueID: a.ID, Author: "actor", Body: "reply", ReplyToUID: c.UID, ReplyKind: "reply"})
			require.NoError(t, err)
			// A comment can leave updated_at different from replay until the next issue change.
			t.Run("last comment", func(t *testing.T) { verify(t, false) })
			_, _, err = s.AddLabelAndEvent(ctx, a.ID, db.LabelEventParams{EventType: "issue.labeled", Label: "red", Actor: "actor"})
			require.NoError(t, err)
			if role == "hub" {
				target := createCursorIssue(ctx, t, s, p.ID, "target")
				createCursorLink(ctx, t, s, a, target, "related")
				_, err = s.PurgeIssue(ctx, target.ID, "actor", nil)
				require.NoError(t, err)
				// Purging the target removes the link event but leaves the source timestamp behind.
				t.Run("purged link", func(t *testing.T) { verify(t, false) })
			}
			createCursorLink(ctx, t, s, a, b, "parent")
			snapshot := func() []any {
				issue, err := s.IssueByID(ctx, a.ID)
				require.NoError(t, err)
				project, err := s.ProjectByID(ctx, p.ID)
				require.NoError(t, err)
				binding, err := s.FederationBindingByProject(ctx, p.ID)
				require.NoError(t, err)
				cursor, err := s.MaxEventID(ctx)
				require.NoError(t, err)
				return []any{issue, project, binding, cursor}
			}
			before := snapshot()
			verify(t, false)
			verify(t, true)
			require.Equal(t, before, snapshot())
			for _, tc := range []struct {
				kind, query string
				id          int64
			}{
				{"comments", "UPDATE comments SET reply_to_uid=NULL,reply_kind=NULL WHERE id=$1", reply.ID},
				{"comments", "UPDATE comments SET body='wrong' WHERE id=$1", c.ID},
				{"issues", "UPDATE issues SET status='closed' WHERE id=$1", a.ID},
				{"issues", "UPDATE issues SET title='wrong' WHERE id=$1", b.ID},
				{"labels", "DELETE FROM issue_labels WHERE issue_id=$1", a.ID},
				{"links", "DELETE FROM links WHERE from_issue_id=$1", a.ID},
				{"project_metadata", "UPDATE projects SET metadata='{}' WHERE id=$1", p.ID},
			} {
				if role == "spoke" && tc.kind != "links" {
					continue
				}
				t.Run(tc.kind, func(t *testing.T) {
					_, err := sqlStore.ExecContext(t.Context(), tc.query, tc.id)
					require.NoError(t, err)
					want := []db.FederationDrift{{Kind: tc.kind, Project: p.Name}}
					if tc.kind == "issues" && tc.id == b.ID {
						want[0].Project = q.Name
					}
					if tc.kind == "links" {
						want = append(want, db.FederationDrift{Kind: "links", Project: q.Name})
					}
					verify(t, false, want...)
					verify(t, true, want...)
					verify(t, true)
				})
			}
			if role == "hub" {
				t.Run("snapshot link time", func(t *testing.T) {
					_, err := sqlStore.ExecContext(t.Context(), "UPDATE links SET created_at='2001-01-01T00:00:00Z' WHERE id=$1", original.ID)
					require.NoError(t, err)
					want := db.FederationDrift{Kind: "links", Project: p.Name}
					verify(t, false, want)
					verify(t, true, want)
					link, err := s.LinkByEndpoints(ctx, original.FromIssueID, original.ToIssueID, original.Type)
					require.NoError(t, err)
					require.True(t, original.CreatedAt.Equal(link.CreatedAt))
				})
				t.Run("attached recurrence", func(t *testing.T) {
					_, err := s.CreateRecurrenceForIssue(ctx, db.CreateRecurrenceForIssueIn{IssueID: a.ID, Recurrence: db.CreateRecurrenceIn{
						ProjectID: p.ID, Actor: "actor", Rule: "FREQ=DAILY", DTStart: "2027-01-01", Timezone: "UTC", Template: db.RecurrenceTemplate{Title: "daily"},
					}})
					require.NoError(t, err)
					verify(t, true)
					origin := mustUID(t)
					comment := newRemoteEvent(t, p, &a.UID, "issue.commented", "actor", origin, 301, jsontext.Value(`{"comment_uid":"`+mustUID(t)+`","author":"actor","body":"remote","created_at":"2026-05-23T12:00:00Z"}`))
					_, err = s.IngestFederationEvents(ctx, db.FederationIngestParams{ProjectID: p.ID, SpokeInstanceUID: origin, BoundActor: "actor", EventFeatures: db.SupportedEventFeatures, Events: []db.FederationIngestEvent{{SourceEventID: 1, Event: comment}}})
					require.NoError(t, err)
					verify(t, true)
				})
			} else {
				t.Run("snapshot relocation", func(t *testing.T) {
					source, err := s.CreateProject(ctx, "holding")
					require.NoError(t, err)
					prepareRehomePull(t, s, source, p, "pull")
					held := createCursorIssue(ctx, t, s, source.ID, "held")
					event := newRemoteEvent(t, p, &held.UID, "issue.snapshot", "actor", mustUID(t), 9_000_000_000_010, jsontext.Value(`{"uid":"`+held.UID+`","short_id":"`+held.ShortID+`","title":"relocated","body":"","author":"actor","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00Z"}`))
					_, err = s.InsertRemoteEvents(ctx, p.ID, []db.RemoteEvent{event})
					require.NoError(t, err)
					got, err := s.VerifyFederatedProject(ctx, p.ID, true)
					require.NoError(t, err)
					moved, err := s.IssueByID(ctx, held.ID)
					require.NoError(t, err)
					require.Equal(t, p.ID, moved.ProjectID)
					require.Contains(t, got.Drift, db.FederationDrift{Kind: "issues", Project: source.Name})
				})
			}
		})
	}
	t.Run("import", func(t *testing.T) { checkFederationVerifyImport(t, s) })
	return nil
}

func checkFederationVerifyImport(t *testing.T, s db.Storage) {
	ctx := t.Context()
	p, err := s.CreateProject(ctx, "verify-import")
	require.NoError(t, err)
	_, err = s.EnableProjectFederation(ctx, p.ID, "actor")
	require.NoError(t, err)
	created := time.Date(2026, 7, 1, 10, 0, 0, 123456000, time.UTC)
	closed := created.Add(time.Hour)
	reason := "done"
	batch := db.ImportBatchParams{
		ProjectID: p.ID, Source: "tracker", Actor: "actor",
		Items: []db.ImportItem{
			{
				ExternalID: "first", Title: "First", Author: "alice", Status: "open",
				CreatedAt: created, UpdatedAt: created,
				Links: []db.ImportLink{{Type: "blocks", TargetExternalID: "second"}},
			},
			{
				ExternalID: "second", Title: "Second", Author: "bob", Status: "closed",
				CreatedAt: created, UpdatedAt: closed, ClosedAt: &closed, ClosedReason: &reason,
			},
		},
	}
	result, _, err := s.ImportBatch(ctx, batch)
	require.NoError(t, err)
	require.Equal(t, 2, result.Created)
	require.Equal(t, 1, result.Links)
	report, err := s.VerifyFederatedProject(ctx, p.ID, false)
	require.NoError(t, err)
	require.Empty(t, report.Drift)
	repeated, events, err := s.ImportBatch(ctx, batch)
	require.NoError(t, err)
	require.Equal(t, 2, repeated.Unchanged)
	require.Empty(t, events)
}
