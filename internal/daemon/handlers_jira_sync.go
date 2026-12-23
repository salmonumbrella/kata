package daemon

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/issuesync"
	"go.kenn.io/kata/internal/jirasync"
	"go.kenn.io/kata/internal/timeparse"
)

const issueSyncProviderJira = "jira"

func jiraSyncEnableParams(ctx context.Context, cfg ServerConfig, in *api.EnableIssueSyncRequest) (db.UpsertIssueSyncBindingParams, error) {
	var empty db.UpsertIssueSyncBindingParams
	invalid := func(message string) error { return api.NewError(http.StatusBadRequest, "validation", message, "", nil) }
	settings, err := config.NormalizeJiraSyncConfig(cfg.JiraSyncConfig)
	if err != nil || settings.BaseURL == "" {
		return empty, invalid("configure jira_sync on the daemon")
	}
	options := map[string]string{}
	for key, v := range in.Body.Config {
		switch key {
		case "title_prefix":
			if _, ok := v.(bool); !ok {
				return empty, invalid("title_prefix must be a boolean")
			}
		case "project", "since", "closed_status", "open_status", "issue_type", "resolution":
			value, ok := v.(string)
			if !ok || (key == "project" || key == "issue_type") && strings.TrimSpace(value) == "" {
				return empty, invalid("invalid Jira " + key)
			}
			options[key] = strings.TrimSpace(value)
		default:
			return empty, invalid("unknown Jira sync config key")
		}
	}
	selector := options["project"]
	interval := 300
	expected := &db.IssueSyncBindingPrecondition{}
	previous := jirasync.Config{TitlePrefix: true, StatusSync: "one-way"}
	existing, err := cfg.DB.IssueSyncBindingByProject(ctx, in.ProjectID)
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		return empty, issueSyncStorageError(err, issueSyncProviderJira)
	}
	if err == nil {
		if existing.Provider != issueSyncProviderJira {
			return empty, issueSyncStorageError(db.ErrIssueSyncProjectAlreadyBound, issueSyncProviderJira)
		}
		previous, err = jirasync.DecodeConfig(existing.Config)
		if err != nil {
			return empty, invalid("stored Jira config is invalid")
		}
		if previous.BaseURL != settings.BaseURL {
			return empty, invalid("Jira source identity is immutable")
		}
		if selector == "" {
			selector = previous.ProjectID
		}
		interval = existing.IntervalSeconds
		expected = &db.IssueSyncBindingPrecondition{ID: existing.ID, Config: existing.Config, IntervalSeconds: existing.IntervalSeconds}
	}
	previous.StatusSync, err = issueSyncMode(in.Body.StatusSync, previous.StatusSync)
	if err != nil {
		return empty, err
	}
	if prefix, ok := in.Body.Config["title_prefix"].(bool); ok {
		previous.TitlePrefix = prefix
	}
	if resolution, ok := options["resolution"]; ok {
		previous.Resolution = resolution
	}
	if since, ok := options["since"]; ok {
		cutoff, err := timeparse.SyncSince("jira", since)
		if err != nil {
			return empty, invalid(err.Error())
		}
		previous.Since = ""
		if cutoff != nil {
			previous.Since = cutoff.Format(time.RFC3339)
		}
	}
	interval, err = issueSyncIntervalSeconds(in.Body, interval, "Jira")
	if err != nil {
		return empty, err
	}
	if err := issueSyncEnableAuthority(ctx, cfg.DB, in.ProjectID, issueSyncProviderJira); err != nil {
		return empty, err
	}
	client, err := jirasync.NewClient(settings, nil)
	if err != nil {
		return empty, invalid("invalid Jira daemon configuration")
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	client = client.ForRun()
	project, err := client.Project(ctx, selector)
	if err != nil {
		return empty, jiraProjectLookupError(err)
	}
	if expected.ID != 0 && previous.ProjectID != project.ID {
		return empty, invalid("Jira source identity is immutable")
	}
	previous.BaseURL, previous.ProjectID = settings.BaseURL, project.ID
	resolved, err := client.ResolveOptions(ctx, previous, options)
	if err != nil {
		if _, ok := errors.AsType[*issuesync.StatusError](err); ok {
			return empty, jiraProjectLookupError(err)
		}
		return empty, invalid(err.Error())
	}
	raw, err := jirasync.EncodeConfig(resolved)
	if err != nil {
		return empty, invalid("invalid Jira project identity")
	}
	name := project.Name
	if strings.TrimSpace(name) == "" {
		name = project.Key
	}
	return db.UpsertIssueSyncBindingParams{ProjectID: in.ProjectID, Provider: issueSyncProviderJira, SourceKey: resolved.SourceKey(), RemoteID: project.ID, DisplayName: name, Config: raw, IntervalSeconds: interval, ExpectedBinding: expected}, nil
}

func jiraProjectLookupError(err error) error {
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, jirasync.ErrInvalidProjectSelector) {
		return api.NewError(http.StatusBadRequest, "validation", "invalid Jira project selector", "", nil)
	}
	if errors.Is(err, jirasync.ErrCredentialsUnavailable) {
		return api.NewError(http.StatusServiceUnavailable, "jira_credentials_unavailable", "Jira credentials are unavailable on the daemon", "configure Jira credentials on the daemon", nil)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return api.NewError(http.StatusGatewayTimeout, "jira_timeout", "Jira project lookup timed out", "try again", nil)
	}
	if status, ok := errors.AsType[*issuesync.StatusError](err); ok {
		if status.AuthFailure {
			return api.NewError(http.StatusBadGateway, "jira_auth", "Jira rejected the daemon credentials or project access", "check Jira credentials and permissions", nil)
		}
		if status.HTTPStatus == http.StatusTooManyRequests {
			var data map[string]any
			if status.RetryAfter > 0 {
				data = map[string]any{"retry_after_seconds": int(status.RetryAfter / time.Second)}
			}
			return api.NewError(http.StatusTooManyRequests, "jira_rate_limited", "Jira rate limited the project lookup", "try again later", data)
		}
		if status.HTTPStatus == http.StatusNotFound {
			return api.NewError(http.StatusBadRequest, "validation", "Jira project was not found", "check the project selector and permissions", nil)
		}
	}
	return api.NewError(http.StatusBadGateway, "jira_unavailable", "Jira project lookup failed", "check the Jira service and try again", nil)
}

func jiraSyncRunner(cfg ServerConfig) *issuesync.Runner {
	client, _ := jirasync.NewClient(cfg.JiraSyncConfig, nil)
	return jirasync.NewRunner(issuesync.RunnerConfig{Store: cfg.DB, Progress: cfg.JiraSyncProgress, EventSink: githubSyncEventSink(cfg), Logger: cfg.Logger}, client)
}
