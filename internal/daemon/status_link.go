package daemon

import (
	"context"
	"fmt"
	"time"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/githubsync"
	"go.kenn.io/kata/internal/issuesync"
	"go.kenn.io/kata/internal/linearsync"
	"go.kenn.io/kata/internal/notionsync"
	"go.kenn.io/kata/internal/planesync"
	"go.kenn.io/kata/internal/tickticksync"
	"go.kenn.io/kata/internal/todoistsync"
	"go.kenn.io/kata/internal/twentysync"
)

// defaultStatusLinkResolver uses the same provider sessions as status polling.
// It deliberately never calls content preparation, publication, or import
// ownership code.
func defaultStatusLinkResolver(cfg ServerConfig) func(context.Context, db.IssueSyncBinding, db.IssueStatusMapping, string) (issuesync.StatusLinkResolution, error) {
	return func(ctx context.Context, binding db.IssueSyncBinding, mapping db.IssueStatusMapping, externalID string) (issuesync.StatusLinkResolution, error) {
		switch binding.Provider {
		case "github":
			return githubsync.ResolveStatusLink(ctx, cfg.GitHubSyncFetcher, binding, externalID)
		case "notion":
			return resolveWithAdapter(ctx, notionsync.NewAdapter(cfg.DB, cfg.NotionSyncFetcher), binding, mapping, externalID)
		case "plane":
			return resolveWithAdapter(ctx, planesync.NewAdapter(cfg.DB, cfg.PlaneSyncFetcher), binding, mapping, externalID)
		case "linear":
			return resolveWithAdapter(ctx, linearsync.NewAdapter(cfg.DB, cfg.LinearSyncFetcher), binding, mapping, externalID)
		case "twenty":
			return resolveWithAdapter(ctx, twentysync.NewAdapter(cfg.DB, cfg.TwentySyncFetcher), binding, mapping, externalID)
		case "todoist":
			return resolveWithAdapter(ctx, todoistsync.NewAdapter(cfg.DB, cfg.TodoistSyncFetcher), binding, mapping, externalID)
		case "ticktick":
			return resolveWithAdapter(ctx, tickticksync.NewAdapter(cfg.DB, cfg.TickTickSyncFetcher), binding, mapping, externalID)
		default:
			return issuesync.StatusLinkResolution{}, fmt.Errorf("status linking is unavailable for provider %q", binding.Provider)
		}
	}
}

func resolveWithAdapter(ctx context.Context, adapter issuesync.StatusAdapter, binding db.IssueSyncBinding, mapping db.IssueStatusMapping, externalID string) (issuesync.StatusLinkResolution, error) {
	run, err := adapter.OpenStatus(ctx, binding, time.Now().UTC())
	if err != nil {
		return issuesync.StatusLinkResolution{}, err
	}
	mapping.Mapping.ExternalID = externalID
	return issuesync.ResolveExistingStatus(ctx, run, mapping, binding.SourceKey, externalID)
}
