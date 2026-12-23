package todoistsync

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"go.kenn.io/kata/internal/activity"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/issuesync"
)

// Adapter prepares a complete bounded Todoist batch for the shared import runner.
type Adapter struct {
	store   db.Storage
	fetcher Fetcher
}

// NewAdapter connects daemon-owned reads to guarded native imports.
func NewAdapter(store db.Storage, fetcher Fetcher) *Adapter {
	return &Adapter{store: store, fetcher: fetcher}
}

// Provider identifies this collection importer.
func (*Adapter) Provider() string { return "todoist" }

// InitialPhase describes project validation before collection reads.
func (*Adapter) InitialPhase() string { return "project" }

// Prepare completes and validates every read before exposing a batch to storage.
func (a *Adapter) Prepare(ctx context.Context, binding db.IssueSyncBinding, startedAt time.Time) (issuesync.Prepared, error) {
	prepared := issuesync.Prepared{Binding: binding}
	if a.store == nil || a.fetcher == nil || binding.Provider != "todoist" {
		return prepared, fmt.Errorf("todoist adapter requires store, fetcher and Todoist binding")
	}
	c, err := DecodeConfig(binding.Config)
	if err != nil {
		return prepared, err
	}
	if binding.SourceKey != c.SourceKey() || binding.RemoteID != c.RemoteID() {
		return prepared, fmt.Errorf("todoist binding source identity does not match config")
	}
	session, err := a.fetcher.ForRun(ctx, c)
	if err != nil {
		return prepared, err
	}
	project, err := session.Project(ctx, c)
	if err != nil {
		return prepared, err
	}
	// After a successful run, completions resume from the saved cursor.
	var since time.Time
	if binding.LastCursorAt != nil {
		since = binding.LastCursorAt.Add(-historyOverlap)
	}
	issuesync.ReportProgress(ctx, "tasks", 0, 0)
	tasks, err := session.Tasks(ctx, c, since, startedAt)
	if err != nil {
		return prepared, err
	}
	issuesync.ReportProgress(ctx, "tasks", len(tasks), len(tasks))
	batch, err := BuildImportBatch(c, tasks)
	if err != nil {
		return prepared, err
	}
	batch.ProjectID = binding.ProjectID
	if err := a.versionObservations(ctx, binding, &batch, tasks, startedAt); err != nil {
		return prepared, err
	}
	issuesync.ReportProgress(ctx, "content", len(tasks), len(tasks))
	name := project.Name
	if strings.TrimSpace(name) == "" {
		name = "Todoist project " + project.ID
	}
	if name != binding.DisplayName {
		binding, err = a.store.RefreshIssueSyncBinding(ctx, db.IssueSyncBindingUpdateParams{BindingID: binding.ID, DisplayName: name, Config: binding.Config, StartedAt: &startedAt, BindingUpdatedAt: new(binding.UpdatedAt)})
		if err != nil {
			return prepared, err
		}
		prepared.Binding = binding
	}
	prepared.Batch = batch
	return prepared, nil
}

// versionObservations keeps the workflow clock independent of the content
// version when Todoist leaves updated_at unchanged or null.
func (a *Adapter) versionObservations(ctx context.Context, binding db.IssueSyncBinding, batch *db.ImportBatchParams, tasks []Task, startedAt time.Time) error {
	for i, task := range tasks {
		item := &batch.Items[i]
		incoming, recurring := batch.ImportStatusObservations[item.ExternalID]
		if !task.UpdatedAtUnknown && !recurring {
			continue
		}
		mapping, err := a.store.ImportMappingBySource(ctx, binding.ProjectID, binding.SourceKey, "issue", item.ExternalID)
		if errors.Is(err, db.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if recurring {
			reader, ok := a.store.(db.IssueStatusReader)
			if !ok {
				return fmt.Errorf("status storage for Todoist is unavailable")
			}
			guard := db.IssueSyncImportGuard{BindingID: binding.ID, Provider: binding.Provider, StartedAt: startedAt, BindingUpdatedAt: &binding.UpdatedAt}
			current, err := reader.IssueStatusMappingByID(ctx, guard, mapping.ID)
			if err != nil {
				return err
			}
			prior := current.State.Observed
			prev, err := priorOccurrence(prior)
			if err != nil {
				return err
			}
			// A replay, undo or reschedule does not supersede local workflow.
			if prior != nil && prev.date != "" && !prev.advanced(task) {
				// Advance only the checkpoint on an undo or reschedule. In
				// particular, the next completion may restore the original count.
				if !prev.stale(task) && prior.Raw != nil && incoming.Raw != nil && *prior.Raw != *incoming.Raw {
					item.LegacyStatusRaw = prior.Raw
				}
				batch.ImportStatusObservations[item.ExternalID] = *prior
			} else {
				obs := observationAfter(task, prior)
				batch.ImportStatusObservations[item.ExternalID] = db.IssueStatusObservation{Raw: obs.RawStatus, Version: obs.Version}
			}
		}
		if !task.UpdatedAtUnknown || mapping.SourceUpdatedAt == nil || mapping.IssueID == nil || !mapping.SourceUpdatedAt.After(item.UpdatedAt) {
			continue
		}
		// Publication dates a mapping ahead of its issue when the title or body
		// changed in Kata while the create was in flight. The issue never
		// reflected that version, so moving the task up to it would import the
		// unchanged task as newer content and replace the edit.
		issue, err := a.store.IssueByID(ctx, *mapping.IssueID)
		if err != nil {
			return err
		}
		if !issue.UpdatedAt.Before(*mapping.SourceUpdatedAt) {
			item.UpdatedAt = *mapping.SourceUpdatedAt
		}
	}
	return nil
}

// RunnerConfig supplies the existing durable worker, scheduling and event lifecycle.
type RunnerConfig struct {
	Store          db.Storage
	Fetcher        Fetcher
	Progress       *issuesync.ProgressTracker
	Clock          func() time.Time
	Logger         *slog.Logger
	Interval       time.Duration
	Wake           <-chan struct{}
	EventSink      func(context.Context, int64, []db.Event) error
	EventSinkFrom  func(context.Context, int64, []db.Event, activity.Admission) error
	DrainAdmission activity.WaitableAdmission
}

// NewRunner connects Todoist observations and verified status delivery to the shared worker.
func NewRunner(c RunnerConfig) *issuesync.Runner {
	return issuesync.NewRunner(issuesync.RunnerConfig{Store: c.Store, Adapter: NewAdapter(c.Store, c.Fetcher), Progress: c.Progress, Clock: c.Clock, Logger: c.Logger, Interval: c.Interval, Wake: c.Wake, EventSink: c.EventSink, EventSinkFrom: c.EventSinkFrom, DrainAdmission: c.DrainAdmission, RunTimeout: 20 * time.Minute, StaleLockTTL: 30 * time.Minute})
}
