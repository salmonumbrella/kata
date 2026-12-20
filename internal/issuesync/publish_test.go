package issuesync

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
)

type publishFake struct {
	preflight             func(context.Context, db.Issue)
	creates, reads, opens int
	openedBinding         db.IssueSyncBinding
	lastRead              db.IssuePublicationRemote
	create                func(context.Context, func(context.Context) error) (db.IssuePublicationRemote, error)
	read                  func(context.Context, string) (db.IssuePublicationRemote, error)
}

func (f *publishFake) OpenPublish(_ context.Context, binding db.IssueSyncBinding) (PublishSession, error) {
	f.openedBinding = binding
	f.opens++
	return f, nil
}
func (f *publishFake) Create(ctx context.Context, issue db.Issue, admit func(context.Context) error) (db.IssuePublicationRemote, error) {
	if f.preflight != nil {
		f.preflight(ctx, issue)
	}
	f.creates++
	return f.create(ctx, admit)
}
func (f *publishFake) ReadCreated(ctx context.Context, identity db.IssuePublicationRemote) (db.IssuePublicationRemote, error) {
	f.reads++
	f.lastRead = identity
	id := identity.ExternalID
	if f.read != nil {
		return f.read(ctx, id)
	}
	return publishRemote(), nil
}
func publishRemote() db.IssuePublicationRemote {
	return db.IssuePublicationRemote{ExternalID: "page:remote", Status: "open", Version: time.Now().UTC()}
}

func TestPublishCreateAndMappedReplay(t *testing.T) {
	s := testStore(t)
	b := testBinding(t, s, "example-project", "notion")
	i, _, err := s.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: b.ProjectID, Title: "Native", Author: "worker"})
	require.NoError(t, err)
	f := &publishFake{create: func(ctx context.Context, admit func(context.Context) error) (db.IssuePublicationRemote, error) {
		require.NoError(t, admit(ctx))
		pending, e := s.PendingIssuePublication(ctx, b.ProjectID)
		require.NoError(t, e)
		require.Equal(t, "dispatching", pending.Phase)
		return publishRemote(), nil
	}}
	p := NewPublisher(PublisherConfig{Store: s, Adapter: f})
	req := PublishRequest{ProjectID: b.ProjectID, IssueID: i.ID, Provider: "notion", Actor: "worker"}
	result, err := p.Publish(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, "created", result.Result)
	require.Equal(t, i.UID, result.IssueUID)
	result, err = p.Publish(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, "already_published", result.Result)
	require.Equal(t, 1, f.creates)
	require.Equal(t, 1, f.opens)
	pending, err := s.PendingIssuePublication(t.Context(), b.ProjectID)
	require.NoError(t, err)
	require.Nil(t, pending)
}

func TestPublishRetainsPartialIdentityForRecovery(t *testing.T) {
	for _, scenario := range []string{"adopt", "cancellation", "read_404"} {
		t.Run(scenario, func(t *testing.T) {
			s := testStore(t)
			b := testBinding(t, s, "example-project", "notion")
			i, _, err := s.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: b.ProjectID, Title: "Native", Author: "worker"})
			require.NoError(t, err)
			now := time.Now().UTC().Truncate(time.Millisecond)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			f := &publishFake{create: func(ctx context.Context, admit func(context.Context) error) (db.IssuePublicationRemote, error) {
				require.NoError(t, admit(ctx))
				if scenario == "cancellation" {
					cancel()
					return db.IssuePublicationRemote{ExternalID: "page:remote", Locator: "7"}, context.Canceled
				}
				return db.IssuePublicationRemote{ExternalID: "page:remote", Status: "open", Version: now}, errors.New("incomplete observation")
			}}
			p := NewPublisher(PublisherConfig{Store: s, Adapter: f, Clock: func() time.Time { return now }})
			req := PublishRequest{ProjectID: b.ProjectID, IssueID: i.ID, Provider: "notion", Actor: "worker"}
			_, err = p.Publish(ctx, req)
			require.Error(t, err)
			pending, err := s.PendingIssuePublication(t.Context(), b.ProjectID)
			require.NoError(t, err)
			require.Equal(t, "created", pending.Phase)
			require.Equal(t, "page:remote", pending.Remote.ExternalID)
			now = now.Add(time.Hour)
			if scenario == "read_404" {
				f.read = func(context.Context, string) (db.IssuePublicationRemote, error) {
					return db.IssuePublicationRemote{}, errors.New("404 secret")
				}
				_, err = p.Publish(t.Context(), req)
				require.ErrorContains(t, err, "publication_recovery_read_failed")
				require.NotContains(t, err.Error(), "secret")
				saved, err := s.PendingIssuePublication(t.Context(), b.ProjectID)
				require.NoError(t, err)
				require.Equal(t, pending.AttemptUID, saved.AttemptUID)
			} else {
				if scenario == "adopt" {
					req.Adopt = "page:remote"
				}
				result, err := p.Publish(t.Context(), req)
				require.NoError(t, err)
				require.Equal(t, "recovered", result.Result)
				if scenario == "cancellation" {
					require.Equal(t, "7", f.lastRead.Locator, "resumption reads the saved identity, including its locator")
				}
			}
			require.Equal(t, 1, f.creates)
		})
	}
}

func TestPublishAmbiguousNeverRetriesAndAdopts(t *testing.T) {
	for _, resolve := range []bool{false, true} {
		t.Run(map[bool]string{false: "adopt", true: "resolve"}[resolve], func(t *testing.T) {
			s := testStore(t)
			b := testBinding(t, s, "example-project", "notion")
			i, _, err := s.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: b.ProjectID, Title: "Native", Author: "worker"})
			require.NoError(t, err)
			now := time.Now().UTC()
			f := &publishFake{create: func(ctx context.Context, admit func(context.Context) error) (db.IssuePublicationRemote, error) {
				require.NoError(t, admit(ctx))
				return db.IssuePublicationRemote{}, errors.New("secret provider diagnostics")
			}}
			delivered := 0
			p := NewPublisher(PublisherConfig{Store: s, Adapter: f, Clock: func() time.Time { return now }, EventSink: func(_ context.Context, _ int64, ev []db.Event) error { delivered += len(ev); return nil }})
			req := PublishRequest{ProjectID: b.ProjectID, IssueID: i.ID, Provider: "notion", Actor: "worker"}
			_, err = p.Publish(t.Context(), req)
			require.Error(t, err)
			require.NotContains(t, err.Error(), "secret")
			pending, err := s.PendingIssuePublication(t.Context(), b.ProjectID)
			require.NoError(t, err)
			require.Equal(t, "dispatching", pending.Phase)
			req.ResolveNotCreated = true
			req.AttemptUID = pending.AttemptUID
			req.Message = "Inspected remote source"
			_, err = p.Publish(t.Context(), req)
			require.ErrorIs(t, err, db.ErrIssueSyncAlreadyRunning)
			now = now.Add(time.Hour)
			req.ResolveNotCreated = false
			req.AttemptUID = ""
			req.Message = ""
			_, err = p.Publish(t.Context(), req)
			require.Error(t, err)
			require.Equal(t, 1, f.creates)
			if resolve {
				req.ResolveNotCreated = true
				req.AttemptUID = "wrong"
				req.Message = "Inspected source"
				_, err = p.Publish(t.Context(), req)
				require.ErrorContains(t, err, "publication_attempt_mismatch")
				req.AttemptUID = pending.AttemptUID
				result, err := p.Publish(t.Context(), req)
				require.NoError(t, err)
				require.Equal(t, "resolved_not_created", result.Result)
				require.Equal(t, 1, delivered)
				saved, err := s.PendingIssuePublication(t.Context(), b.ProjectID)
				require.NoError(t, err)
				require.Nil(t, saved)
				require.Equal(t, 1, f.creates)
				return
			}
			req.Adopt = "remote"
			result, err := p.Publish(t.Context(), req)
			require.NoError(t, err)
			require.Equal(t, "recovered", result.Result)
			require.Equal(t, 1, delivered)
			require.Equal(t, 1, f.creates)
		})
	}
}

func TestPublishRecoveryAndDispatchFences(t *testing.T) {
	for _, scenario := range []string{"disabled_before_send", "disabled_during_send", "restore", "wrong_scope", "validation"} {
		t.Run(scenario, func(t *testing.T) {
			s := testStore(t)
			b := testBinding(t, s, "example-project", "notion")
			i, _, err := s.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: b.ProjectID, Title: "Native", Author: "worker"})
			require.NoError(t, err)
			now := time.Now().UTC()
			dispatched := 0
			disable := func() {
				_, err := s.DisableIssueSyncBindingByID(t.Context(), b.ID)
				require.NoError(t, err)
			}
			f := &publishFake{}
			f.create = func(ctx context.Context, admit func(context.Context) error) (db.IssuePublicationRemote, error) {
				if scenario == "disabled_before_send" {
					disable()
				}
				if err := admit(ctx); err != nil {
					return db.IssuePublicationRemote{}, err
				}
				dispatched++
				if scenario == "validation" {
					return db.IssuePublicationRemote{}, &DefinitiveCreateError{Cause: NewPublicationValidationError(PublicationDestinationUnavailable)}
				}
				if scenario == "disabled_during_send" {
					disable()
				}
				return publishRemote(), nil
			}
			p := NewPublisher(PublisherConfig{Store: s, Adapter: f, Clock: func() time.Time { return now }})
			req := PublishRequest{ProjectID: b.ProjectID, IssueID: i.ID, Provider: "notion", Actor: "worker"}
			if scenario == "restore" || scenario == "wrong_scope" {
				req.Adopt = "remote"
				_, err = p.Publish(t.Context(), req)
				require.Error(t, err)
				require.Zero(t, f.opens)
				disable()
				if scenario == "wrong_scope" {
					f.read = func(context.Context, string) (db.IssuePublicationRemote, error) {
						return db.IssuePublicationRemote{}, fmt.Errorf("wrong source secret: %w", NewPublicationValidationError(PublicationDestinationUnavailable))
					}
				}
			}
			result, err := p.Publish(t.Context(), req)
			if scenario == "restore" {
				require.NoError(t, err)
				require.Equal(t, "recovered", result.Result)
				require.Zero(t, f.creates)
				return
			}
			require.Error(t, err)
			publishErr := err
			pending, err := s.PendingIssuePublication(t.Context(), b.ProjectID)
			require.NoError(t, err)
			if scenario == "wrong_scope" {
				require.ErrorContains(t, publishErr, string(PublicationDestinationUnavailable))
				require.NotContains(t, publishErr.Error(), "secret")
				require.Nil(t, pending)
				return
			}
			if scenario == "disabled_before_send" || scenario == "validation" {
				if scenario == "validation" {
					require.ErrorContains(t, publishErr, string(PublicationDestinationUnavailable))
				}
				if scenario == "validation" {
					require.Equal(t, 1, dispatched)
				} else {
					require.Zero(t, dispatched)
				}
				require.Nil(t, pending)
				return
			}
			require.NotNil(t, pending)
			require.Equal(t, "created", pending.Phase)
			now = now.Add(time.Hour)
			_, err = p.Publish(t.Context(), req)
			require.NoError(t, err)
			require.Equal(t, 1, f.creates)
		})
	}
}

func TestPublishInvalidRecoveryNeverOpensProvider(t *testing.T) {
	for _, req := range []PublishRequest{
		{Adopt: "remote", ResolveNotCreated: true, AttemptUID: "attempt", Message: "inspected"},
		{ResolveNotCreated: true, AttemptUID: "attempt", Message: "  "},
		{ResolveNotCreated: true, Message: "inspected"},
		{AttemptUID: "attempt"},
	} {
		s := testStore(t)
		b := testBinding(t, s, "example-project", "notion")
		i, _, err := s.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: b.ProjectID, Title: "Native", Author: "worker"})
		require.NoError(t, err)
		req.ProjectID = b.ProjectID
		req.IssueID = i.ID
		req.Provider = "notion"
		req.Actor = "worker"
		f := &publishFake{}
		_, err = NewPublisher(PublisherConfig{Store: s, Adapter: f}).Publish(t.Context(), req)
		failure, ok := errors.AsType[*PublishError](err)
		require.True(t, ok, "invalid recovery must return a typed publication error")
		require.Equal(t, "invalid_publish_request", failure.Code)
		require.Zero(t, f.opens)
	}
}

func TestPublishRejectsContentEditedDuringPreflight(t *testing.T) {
	s := testStore(t)
	b := testBinding(t, s, "example-project", "notion")
	i, _, err := s.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: b.ProjectID, Title: "Native", Author: "worker"})
	require.NoError(t, err)
	sent := 0
	f := &publishFake{preflight: func(ctx context.Context, issue db.Issue) {
		edit := db.EditIssueParams{IssueID: issue.ID, Actor: "worker"}
		edit.Title = new("New title")
		_, _, _, err := s.EditIssue(ctx, edit)
		require.NoError(t, err)
	}, create: func(ctx context.Context, admit func(context.Context) error) (db.IssuePublicationRemote, error) {
		if err := admit(ctx); err != nil {
			return db.IssuePublicationRemote{}, err
		}
		sent++
		return publishRemote(), nil
	}}
	_, err = NewPublisher(PublisherConfig{Store: s, Adapter: f}).Publish(t.Context(), PublishRequest{ProjectID: b.ProjectID, IssueID: i.ID, Provider: "notion", Actor: "worker"})
	require.ErrorIs(t, err, db.ErrImportValidation, "the edited title was never sent")
	require.Zero(t, sent)
	pending, err := s.PendingIssuePublication(t.Context(), b.ProjectID)
	require.NoError(t, err)
	require.Nil(t, pending, "an attempt that sent nothing leaves nothing to recover")
	status, err := s.IssueSyncStatusByBinding(t.Context(), b.ID)
	require.NoError(t, err)
	require.Nil(t, status.SyncStartedAt)
}

func TestPublishMappedRecoveryArguments(t *testing.T) {
	s := testStore(t)
	b := testBinding(t, s, "example-project", "notion")
	i, _, err := s.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: b.ProjectID, Title: "Native", Author: "worker"})
	require.NoError(t, err)
	f := &publishFake{create: func(ctx context.Context, admit func(context.Context) error) (db.IssuePublicationRemote, error) {
		require.NoError(t, admit(ctx))
		return publishRemote(), nil
	}, read: func(_ context.Context, id string) (db.IssuePublicationRemote, error) {
		return db.IssuePublicationRemote{ExternalID: id}, nil
	}}
	p := NewPublisher(PublisherConfig{Store: s, Adapter: f})
	req := PublishRequest{ProjectID: b.ProjectID, IssueID: i.ID, Provider: "notion", Actor: "worker"}
	_, err = p.Publish(t.Context(), req)
	require.NoError(t, err)
	t.Run("different adoption", func(t *testing.T) {
		r := req
		r.Adopt = "other"
		_, err := p.Publish(t.Context(), r)
		require.ErrorContains(t, err, "publication_adoption_mismatch")
	})
	t.Run("stale resolution", func(t *testing.T) {
		r := req
		r.ResolveNotCreated = true
		r.AttemptUID = "stale"
		r.Message = "inspected"
		_, err := p.Publish(t.Context(), r)
		require.ErrorContains(t, err, "publication_attempt_mismatch")
	})
}

func TestPublishSelectedSource(t *testing.T) {
	s := testStore(t)
	first := testBinding(t, s, "example-project", "notion")
	second, err := s.UpsertIssueSyncBinding(t.Context(), db.UpsertIssueSyncBindingParams{ProjectID: first.ProjectID, Provider: "notion", SourceKey: "notion:second", RemoteID: "second", DisplayName: "second", Config: []byte(`{}`), IntervalSeconds: 300, AddSource: true})
	require.NoError(t, err)
	issue, _, err := s.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: first.ProjectID, Title: "Native", Author: "worker"})
	require.NoError(t, err)
	f := &publishFake{create: func(ctx context.Context, admit func(context.Context) error) (db.IssuePublicationRemote, error) {
		require.NoError(t, admit(ctx))
		return publishRemote(), nil
	}}
	result, err := NewPublisher(PublisherConfig{Store: s, Adapter: f}).Publish(t.Context(), PublishRequest{ProjectID: first.ProjectID, IssueID: issue.ID, Provider: "notion", SourceKey: second.SourceKey, Actor: "worker"})
	require.NoError(t, err)
	require.Equal(t, second.ID, f.openedBinding.ID)
	require.Equal(t, second.SourceKey, result.SourceKey)
	mapping, err := s.ImportMappingBySource(t.Context(), first.ProjectID, second.SourceKey, "issue", result.ExternalID)
	require.NoError(t, err)
	require.Equal(t, issue.ID, *mapping.IssueID)
	_, err = s.ImportMappingBySource(t.Context(), first.ProjectID, first.SourceKey, "issue", result.ExternalID)
	require.ErrorIs(t, err, db.ErrNotFound)
}

func mirrorPublicationFixture(t *testing.T) (*sqlitestore.Store, db.IssueSyncBinding, db.UpsertIssueSyncBindingParams, db.UpsertIssueSyncBindingParams, db.Issue, db.IssueMirror, time.Time) {
	t.Helper()
	s := testStore(t)
	b := testBinding(t, s, "example-project", "notion")
	destination := db.UpsertIssueSyncBindingParams{ProjectID: b.ProjectID, Provider: b.Provider, SourceKey: b.SourceKey, RemoteID: b.RemoteID, DisplayName: b.DisplayName, Config: []byte(`{"status_sync":"two-way"}`), IntervalSeconds: 300}
	b, err := s.UpsertIssueSyncBinding(t.Context(), destination)
	require.NoError(t, err)
	source := db.UpsertIssueSyncBindingParams{ProjectID: b.ProjectID, Provider: "github", SourceKey: "github:origin", RemoteID: "origin", DisplayName: "Origin", Config: []byte(`{"status_sync":"two-way"}`), IntervalSeconds: 300}
	origin, err := s.UpsertIssueSyncBinding(t.Context(), source)
	require.NoError(t, err)
	now := time.Now().UTC().Truncate(time.Millisecond)
	_, _, err = s.ImportBatch(t.Context(), db.ImportBatchParams{ProjectID: b.ProjectID, Source: source.SourceKey, Actor: "sync", IssueSyncGuard: claimStatusImport(t, s, origin), MirrorDestinations: []string{b.SourceKey}, Items: []db.ImportItem{{ExternalID: "original", Title: "Current", Body: "private", Author: "worker", Status: "open", CreatedAt: now, UpdatedAt: now}}})
	require.NoError(t, err)
	mapping, err := s.ImportMappingBySource(t.Context(), b.ProjectID, source.SourceKey, "issue", "original")
	require.NoError(t, err)
	issue, err := s.IssueByID(t.Context(), *mapping.IssueID)
	require.NoError(t, err)
	queued, err := s.ListIssueMirrors(t.Context(), b.ProjectID, 10, nil)
	require.NoError(t, err)
	require.Len(t, queued, 1)
	return s, b, source, destination, issue, queued[0], now
}

func TestMirrorPublicationPayloadAndRecovery(t *testing.T) {
	s, b, _, _, imported, work, now := mirrorPublicationFixture(t)
	queueKey := db.IssueMirrorMetaKey(work.ProjectUID, work.IssueUID, work.DestinationKey)
	f := &publishFake{create: func(ctx context.Context, admit func(context.Context) error) (db.IssuePublicationRemote, error) {
		require.NoError(t, admit(ctx))
		return db.IssuePublicationRemote{}, errors.New("lost response")
	}}
	p := NewPublisher(PublisherConfig{Store: s, Adapter: f, Clock: func() time.Time { return now }})
	req := PublishRequest{ProjectID: b.ProjectID, IssueID: imported.ID, Provider: "notion", Actor: "worker", MirrorOriginKey: work.SourceKey, MirrorTitle: work.Title, MirrorQueueKey: queueKey}
	bad := req
	bad.MirrorQueueKey = "unrelated-meta"
	_, err := p.Publish(t.Context(), bad)
	require.Error(t, err)
	require.Zero(t, f.creates)
	_, err = p.Publish(t.Context(), req)
	require.ErrorContains(t, err, "publication_create_unconfirmed")
	pending, err := s.PendingIssuePublication(t.Context(), b.ProjectID)
	require.NoError(t, err)
	require.Equal(t, "github:origin", pending.MirrorOriginKey)
	// Simulate an older daemon rewriting the journal without mirror fields.
	pending.MirrorOriginKey, pending.MirrorQueueKey = "", ""
	raw, err := json.Marshal(pending)
	require.NoError(t, err)
	_, err = s.ExecContext(t.Context(), `UPDATE meta SET value=? WHERE key=?`, string(raw), db.IssuePublicationMetaPrefix+imported.ProjectUID)
	require.NoError(t, err)
	recovered, err := s.PendingIssuePublication(t.Context(), b.ProjectID)
	require.NoError(t, err)
	require.Equal(t, "github:origin", recovered.MirrorOriginKey)
	queued, err := s.ListIssueMirrors(t.Context(), b.ProjectID, 10, nil)
	require.NoError(t, err)
	require.Len(t, queued, 1)
	now = now.Add(time.Hour)
	// Operator recovery has no mirror settings and must still attach status-only.
	f.read = func(context.Context, string) (db.IssuePublicationRemote, error) {
		return db.IssuePublicationRemote{ExternalID: "page:remote", Status: "closed", Version: now}, nil
	}
	req.MirrorOriginKey, req.MirrorTitle, req.MirrorQueueKey, req.Adopt = "", "", "", "page:remote"
	result, err := p.Publish(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, "recovered", result.Result)
	mapping, err := s.ImportMappingBySource(t.Context(), b.ProjectID, b.SourceKey, "issue", "page:remote")
	require.NoError(t, err)
	require.True(t, mapping.StatusOnly)
	queued, err = s.ListIssueMirrors(t.Context(), b.ProjectID, 10, nil)
	require.NoError(t, err)
	require.Empty(t, queued)
	require.Equal(t, 1, f.creates)
	due, err := s.ListDueIssueSyncBindings(t.Context(), b.Provider, now, now.Add(-time.Minute), 10)
	require.NoError(t, err)
	require.Len(t, due, 1, "mirror claims must not postpone destination sync")
	require.Equal(t, b.ID, due[0].ID)
	remoteStatus := &statusTestRun{read: func(context.Context, db.IssueStatusMapping) (StatusObservation, error) {
		return observed("closed", now), nil
	}}
	adapter := statusAdapter(b, remoteStatus)
	adapter.prepare = func(context.Context, db.IssueSyncBinding, time.Time) (Prepared, error) {
		return Prepared{}, errors.New("content unavailable")
	}
	runner := NewRunner(RunnerConfig{Store: s, Adapter: adapter, Clock: func() time.Time { return now.Add(time.Minute) }})
	_, _ = runner.RunOnce(t.Context(), b.ID)
	imported, err = s.IssueByID(t.Context(), imported.ID)
	require.NoError(t, err)
	require.Equal(t, "closed", imported.Status)
}

func TestMirrorPublicationSkipsClosedAndFencesModeChanges(t *testing.T) {
	for _, scenario := range []string{"closed", "closed_during_preflight", "source_mode", "destination_mode"} {
		t.Run(scenario, func(t *testing.T) {
			s, b, source, destination, issue, work, _ := mirrorPublicationFixture(t)
			key := db.IssueMirrorMetaKey(work.ProjectUID, work.IssueUID, work.DestinationKey)
			var err error
			if scenario == "closed" {
				_, _, _, err = s.CloseIssue(t.Context(), issue.ID, "done", "worker", "done", nil)
				require.NoError(t, err)
			}
			f := &publishFake{preflight: func(ctx context.Context, _ db.Issue) {
				if scenario == "closed_during_preflight" {
					_, _, _, err = s.CloseIssue(ctx, issue.ID, "done", "worker", "done", nil)
					require.NoError(t, err)
				}
				if scenario == "source_mode" {
					source.Config = []byte(`{"status_sync":"one-way"}`)
					_, err = s.UpsertIssueSyncBinding(ctx, source)
					require.NoError(t, err)
				}
				if scenario == "destination_mode" {
					destination.Config = []byte(`{"status_sync":"one-way"}`)
					_, err = s.UpsertIssueSyncBinding(ctx, destination)
					require.NoError(t, err)
				}
			}, create: func(ctx context.Context, admit func(context.Context) error) (db.IssuePublicationRemote, error) {
				return db.IssuePublicationRemote{}, admit(ctx)
			}}
			p := NewPublisher(PublisherConfig{Store: s, Adapter: f})
			request := PublishRequest{ProjectID: work.ProjectID, IssueID: work.IssueID, Provider: b.Provider, SourceKey: work.DestinationKey, Actor: "worker", MirrorOriginKey: work.SourceKey, MirrorTitle: work.Title, MirrorQueueKey: key}
			result, err := p.Publish(t.Context(), request)
			if scenario == "closed" {
				require.NoError(t, err)
				require.Equal(t, "mirror_skipped_closed", result.Result)
				require.Zero(t, f.creates)
				var count int
				require.NoError(t, s.QueryRowContext(t.Context(), `SELECT count(*) FROM meta WHERE key=?`, key).Scan(&count))
				require.Equal(t, 1, count)
				_, _, _, err = s.ReopenIssue(t.Context(), issue.ID, "worker")
				require.NoError(t, err)
				f.create = func(ctx context.Context, admit func(context.Context) error) (db.IssuePublicationRemote, error) {
					if err := admit(ctx); err != nil {
						return db.IssuePublicationRemote{}, err
					}
					return publishRemote(), nil
				}
				result, err = p.Publish(t.Context(), request)
				require.NoError(t, err)
				require.Equal(t, "created", result.Result)
				require.Equal(t, 1, f.creates)
			} else {
				require.Error(t, err)
				pending, e := s.PendingIssuePublication(t.Context(), b.ProjectID)
				require.NoError(t, e)
				require.Nil(t, pending)
				if scenario == "closed_during_preflight" {
					result, err = p.Publish(t.Context(), request)
					require.NoError(t, err)
					require.Equal(t, "mirror_skipped_closed", result.Result)
				}
			}
		})
	}
}

func TestMirrorPublicationLeavesDestinationDue(t *testing.T) {
	s, b, _, _, _, work, now := mirrorPublicationFixture(t)
	f := &publishFake{create: func(ctx context.Context, admit func(context.Context) error) (db.IssuePublicationRemote, error) {
		require.NoError(t, admit(ctx))
		return publishRemote(), nil
	}}
	p := NewPublisher(PublisherConfig{Store: s, Adapter: f, Clock: func() time.Time { return now }})
	_, err := p.Publish(t.Context(), PublishRequest{ProjectID: work.ProjectID, IssueID: work.IssueID, Provider: b.Provider, SourceKey: work.DestinationKey, Actor: "worker", MirrorOriginKey: work.SourceKey, MirrorTitle: work.Title, MirrorQueueKey: db.IssueMirrorMetaKey(work.ProjectUID, work.IssueUID, work.DestinationKey)})
	require.NoError(t, err)
	due, err := s.ListDueIssueSyncBindings(t.Context(), b.Provider, now, now.Add(-time.Hour), 10)
	require.NoError(t, err)
	require.Len(t, due, 1)
	require.Equal(t, b.ID, due[0].ID)
}
