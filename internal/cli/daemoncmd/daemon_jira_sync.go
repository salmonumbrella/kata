package daemoncmd

import (
	"context"
	"log"
	"log/slog"
	"time"

	"go.kenn.io/kata/internal/activity"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/issuesync"
	"go.kenn.io/kata/internal/jirasync"
)

func startJiraSyncRunner(
	ctx context.Context,
	workers *DaemonWorkerGroup,
	drainAdmission activity.WaitableAdmission,
	store db.Storage,
	settings config.JiraSyncConfig,
	publisher httpd.EventPublisher,
	daemonLog *log.Logger,
	progress *issuesync.ProgressTracker,
) func() {
	client, _ := jirasync.NewClient(settings, nil)
	return startIssueSyncRunner(ctx, workers, daemonLog, "jira", func(wake <-chan struct{}, logger *slog.Logger) issueSyncDaemonRunner {
		return jirasync.NewRunner(issuesync.RunnerConfig{
			Store:          store,
			Progress:       progress,
			Logger:         logger,
			Interval:       30 * time.Second,
			Wake:           wake,
			DrainAdmission: drainAdmission,
			EventSinkFrom: func(_ context.Context, projectID int64, events []db.Event, fork activity.Admission) error {
				publisher.EventsFrom(projectID, events, fork)
				return nil
			},
		}, client)
	})
}
