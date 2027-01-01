package daemoncmd

import (
	"context"
	"log"
	"log/slog"
	"time"

	"go.kenn.io/kata/internal/activity"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/issuesync"
	"go.kenn.io/kata/internal/roamsync"
)

func startRoamResearchSyncRunner(ctx context.Context, workers *DaemonWorkerGroup, drain activity.WaitableAdmission, store db.Storage, pin config.RoamResearchSyncConfig, daemonLog *log.Logger, progress *issuesync.ProgressTracker) func() {
	if pin.Graph == "" {
		return nil
	}
	return startIssueSyncRunner(ctx, workers, daemonLog, roamsync.Provider, func(wake <-chan struct{}, logger *slog.Logger) issueSyncDaemonRunner {
		return roamsync.NewRunner(pin, issuesync.RunnerConfig{
			Store: store, Progress: progress, Logger: logger,
			Interval: 30 * time.Second, Wake: wake, DrainAdmission: drain,
		})
	})
}
