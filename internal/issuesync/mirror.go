package issuesync

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"go.kenn.io/kata/internal/activity"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
)

// StatusMirrors shares the daemon's routes and publication adapters across
// manual and scheduled syncs. A nil configuration leaves mirroring off.
type StatusMirrors struct {
	Routes  []config.StatusMirror
	Adapter func(provider string) PublishAdapter
}

func (m *StatusMirrors) destinations(project, source string) []string {
	for _, route := range m.Routes {
		if route.Project == project && route.Source == source {
			return route.Destinations
		}
	}
	return nil
}

func (r *Runner) mirrorBinding(ctx context.Context, projectID int64, key string) (bool, error) {
	provider, _, _ := strings.Cut(key, ":")
	b, err := r.config.Store.IssueSyncBindingBySource(ctx, projectID, provider, key)
	if errors.Is(err, db.ErrNotFound) {
		return false, nil
	}
	if err != nil || !b.Enabled {
		return false, err
	}
	mode, err := db.IssueStatusMode(b.Config)
	return mode == "two-way", err
}

func (r *Runner) mirrorDestinations(ctx context.Context, source db.IssueSyncBinding) ([]string, error) {
	project, err := r.config.Store.ProjectByID(ctx, source.ProjectID)
	if err != nil {
		return nil, err
	}
	var destinations []string
	for _, key := range r.config.Mirrors.destinations(project.Name, source.SourceKey) {
		ok, err := r.mirrorBinding(ctx, project.ID, key)
		if err != nil {
			return nil, err
		}
		if ok {
			destinations = append(destinations, key)
		}
	}
	return destinations, nil
}

// Run after releasing the sync claim. Queued work survives a busy destination,
// an interrupted run, or a configuration change that pauses the route.
func (r *Runner) deliverMirrors(ctx context.Context, projectID int64, fork activity.Admission) {
	queue, ok := r.config.Store.(db.IssueMirrorStore)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	work, err := queue.ListIssueMirrors(ctx, projectID, 10)
	if err != nil {
		r.config.Logger.Warn("list status mirrors", "error", err)
		return
	}
	if len(work) == 0 {
		return
	}
	project, err := r.config.Store.ProjectByID(ctx, projectID)
	if err != nil {
		r.config.Logger.Warn("load status mirror project", "error", err)
		return
	}
	for _, m := range work {
		if ctx.Err() != nil {
			return
		}
		if m.ProjectUID != project.UID || !slices.Contains(r.config.Mirrors.destinations(project.Name, m.SourceKey), m.DestinationKey) {
			continue
		}
		if err := r.deliverMirror(ctx, queue, m, fork); err != nil && !errors.Is(err, db.ErrIssueSyncAlreadyRunning) {
			r.config.Logger.Warn("status mirror pending", "issue_uid", m.IssueUID, "destination", m.DestinationKey, "error", err)
		}
	}
}

func (r *Runner) deliverMirror(ctx context.Context, queue db.IssueMirrorStore, m db.IssueMirror, fork activity.Admission) error {
	for _, key := range []string{m.SourceKey, m.DestinationKey} {
		if ok, err := r.mirrorBinding(ctx, m.ProjectID, key); err != nil || !ok {
			return err
		}
	}
	provider, _, _ := strings.Cut(m.DestinationKey, ":")
	publisher := NewPublisher(PublisherConfig{
		Store: r.config.Store, Clock: r.config.Clock, Adapter: r.config.Mirrors.Adapter(provider),
		EventSink: func(ctx context.Context, projectID int64, events []db.Event) error {
			r.emitEvents(ctx, projectID, events, fork)
			return nil
		},
	})
	result, err := publisher.Publish(ctx, PublishRequest{
		ProjectID: m.ProjectID, IssueID: m.IssueID, Actor: "status-mirror",
		Provider: provider, SourceKey: m.DestinationKey, MirrorOriginKey: m.SourceKey,
		MirrorTitle: m.Title, MirrorQueueKey: db.IssueMirrorMetaKey(m.ProjectUID, m.IssueUID, m.DestinationKey),
	})
	if err == nil && result.Result == "already_published" {
		return queue.ClearIssueMirror(ctx, m)
	}
	return err
}
