package issuesync

import (
	"context"
	"errors"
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

// activeMirrorRoutes selects one source at import or all current routes before
// applying the delivery limit. Paused routes must not crowd out eligible work.
func (r *Runner) activeMirrorRoutes(ctx context.Context, projectID int64, source string) (map[string][]string, error) {
	project, err := r.config.Store.ProjectByID(ctx, projectID)
	if err != nil {
		return nil, err
	}
	routes := make(map[string][]string)
	for _, route := range r.config.Mirrors.Routes {
		if route.Project != project.Name || (source != "" && route.Source != source) {
			continue
		}
		active, err := r.mirrorBinding(ctx, projectID, route.Source)
		if err != nil {
			return nil, err
		}
		if !active {
			continue
		}
		for _, key := range route.Destinations {
			ok, err := r.mirrorBinding(ctx, projectID, key)
			if err != nil {
				return nil, err
			}
			if !ok {
				if source != "" {
					r.config.Logger.Warn("status mirror skipped: check the destination key and enable two-way status sync",
						"project", project.Name, "source", route.Source, "destination", key)
				}
				continue
			}
			routes[route.Source] = append(routes[route.Source], key)
		}
	}
	return routes, nil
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
	routes, err := r.activeMirrorRoutes(ctx, projectID, "")
	if err != nil {
		r.config.Logger.Warn("load status mirror routes", "error", err)
		return
	}
	if len(routes) == 0 {
		return
	}
	work, err := queue.ListIssueMirrors(ctx, projectID, 10, routes)
	if err != nil {
		r.config.Logger.Warn("list status mirrors", "error", err)
		return
	}
	for _, m := range work {
		if ctx.Err() != nil {
			return
		}
		if err := r.deliverMirror(ctx, queue, m, fork); err != nil && !errors.Is(err, db.ErrIssueSyncAlreadyRunning) {
			r.config.Logger.Warn("status mirror pending", "issue_uid", m.IssueUID, "destination", m.DestinationKey, "error", err)
		}
	}
}

func (r *Runner) deliverMirror(ctx context.Context, queue db.IssueMirrorStore, m db.IssueMirror, fork activity.Admission) error {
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
