package todoistsync

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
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
	var previous, missing []string
	if c.StatusSync == "one-way" {
		previous = searchedTasks(binding.Config)
		tasks, missing, err = a.recoverMissing(ctx, binding, session, c, startedAt, tasks, previous)
		if err != nil {
			return prepared, err
		}
	}
	issuesync.ReportProgress(ctx, "tasks", len(tasks), len(tasks))
	batch, err := BuildImportBatch(c, tasks)
	if err != nil {
		return prepared, err
	}
	batch.ProjectID = binding.ProjectID
	if err := a.versionUnknownUpdates(ctx, binding, &batch, tasks); err != nil {
		return prepared, err
	}
	if c.StatusSync == "two-way" {
		batch.ImportStatusObservations = occurrenceObservations(tasks, startedAt)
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
	if !slices.Equal(previous, missing) {
		prepared.Finalize = a.recordSearch(binding, startedAt, missing)
	}
	prepared.Batch = batch
	return prepared, nil
}

// recoverMissing searches once per disappearance. A completion can predate
// the last edit, so search from creation for all newly missing tasks together.
func (a *Adapter) recoverMissing(ctx context.Context, binding db.IssueSyncBinding, session Session, c Config, startedAt time.Time, tasks []Task, previous []string) ([]Task, []string, error) {
	visible := make(map[string]bool, len(tasks))
	for _, task := range tasks {
		visible["task:"+task.ID] = true
	}
	missing, err := issuesync.OpenMissingIssues(ctx, a.store, binding, func(id string) (bool, error) {
		return visible[id], nil
	})
	if err != nil {
		return nil, nil, err
	}
	ids := slices.Sorted(maps.Keys(missing))
	var since time.Time
	for _, id := range ids {
		if _, searched := slices.BinarySearch(previous, id); searched {
			delete(missing, id)
			continue
		}
		if created := missing[id].Issue.CreatedAt; since.IsZero() || created.Before(since) {
			since = created
		}
	}
	if len(missing) == 0 {
		return tasks, ids, nil
	}
	rows, err := session.Tasks(ctx, c, since, startedAt)
	if err != nil {
		return nil, nil, err
	}
	for _, task := range rows {
		item, ok := missing["task:"+task.ID]
		if !ok {
			continue
		}
		// An older occurrence doesn't establish that the series ended.
		last := item.Mapping.SourceUpdatedAt
		if task.Recurring && task.Checked && (task.CompletedAt == nil || last == nil || !task.CompletedAt.After(*last)) {
			continue
		}
		if !task.Checked {
			// The task returned during the search. Its next disappearance is new.
			visible["task:"+task.ID] = true
		}
		tasks = append(tasks, task)
	}
	ids = slices.DeleteFunc(ids, func(id string) bool { return visible[id] })
	return tasks, ids, nil
}

// occurrenceObservations reports the current date of each open repeating task.
// When the date differs from the one imported before, the import drops a
// pending close and reopens the issue for the new occurrence.
func occurrenceObservations(tasks []Task, startedAt time.Time) map[string]db.IssueStatusObservation {
	observations := map[string]db.IssueStatusObservation{}
	for _, t := range tasks {
		if t.Checked || t.OccurrenceDate == "" {
			continue
		}
		version := t.UpdatedAt
		if t.UpdatedAtUnknown {
			// The fallback time does not change when the task moves on.
			version = startedAt
		}
		observations["task:"+t.ID] = db.IssueStatusObservation{Raw: new("open#" + t.OccurrenceDate), Version: version.Truncate(time.Millisecond)}
	}
	return observations
}

// versionUnknownUpdates keeps tasks with a null updated_at at their last
// imported source version. Once the issue reaches that version, imports can
// apply title, label, status, and title-prefix changes.
func (a *Adapter) versionUnknownUpdates(ctx context.Context, binding db.IssueSyncBinding, batch *db.ImportBatchParams, tasks []Task) error {
	unknown := map[string]bool{}
	for _, t := range tasks {
		if t.UpdatedAtUnknown {
			unknown["task:"+t.ID] = true
		}
	}
	for i := range batch.Items {
		item := &batch.Items[i]
		if !unknown[item.ExternalID] {
			continue
		}
		mapping, err := a.store.ImportMappingBySource(ctx, binding.ProjectID, binding.SourceKey, "issue", item.ExternalID)
		if errors.Is(err, db.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if mapping.SourceUpdatedAt == nil || mapping.IssueID == nil || !mapping.SourceUpdatedAt.After(item.UpdatedAt) {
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
