package jirasync

import (
	"context"
	"errors"
	"strings"
	"time"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/issuesync"
	"go.kenn.io/kata/internal/timeparse"
)

// Adapter prepares Jira observations for the shared import runner.
type Adapter struct {
	Client *Client
	store  db.Storage
}

// NewRunner installs Jira preparation on the shared issue-sync lifecycle.
func NewRunner(cfg issuesync.RunnerConfig, client *Client) *issuesync.Runner {
	cfg.Adapter = &Adapter{Client: client, store: cfg.Store}
	cfg.RunTimeout = 25 * time.Minute
	cfg.StaleLockTTL = 30 * time.Minute
	return issuesync.NewRunner(cfg)
}

// Provider identifies the Jira provider.
func (*Adapter) Provider() string { return "jira" }

// InitialPhase identifies the first sync phase.
func (*Adapter) InitialPhase() string { return "project" }

// Prepare collects Jira observations for import.
func (a *Adapter) Prepare(ctx context.Context, binding db.IssueSyncBinding, startedAt time.Time) (issuesync.Prepared, error) {
	prepared := issuesync.Prepared{Binding: binding}
	s, err := a.session(binding)
	if err != nil {
		return prepared, err
	}
	site, cloud, serverTime, err := s.serverInfo(ctx)
	localTime := time.Now()
	if err != nil {
		return prepared, err
	}
	// Anonymous searches can succeed with an empty result.
	project, err := s.Project(ctx, s.cfg.ProjectID)
	if err != nil {
		return prepared, err
	}
	if project.ID != s.cfg.ProjectID {
		return prepared, errors.New("the Jira project identity changed")
	}
	cutoff, err := timeparse.SyncSince("jira", s.cfg.Since)
	if err != nil {
		return prepared, err
	}
	since := cutoff
	if binding.LastCursorAt != nil {
		jiraTime, err := parseTime(serverTime)
		if err != nil {
			return prepared, errors.New("invalid Jira server time")
		}
		// The cursor is daemon time, but Jira compares updates on its own clock.
		overlap := jiraTime.Add(binding.LastCursorAt.Sub(localTime) - 2*time.Minute)
		if since == nil || overlap.After(*since) {
			since = &overlap
		}
	}
	issuesync.ReportProgress(ctx, "issues", 0, 0)
	rows, err := s.Issues(ctx, s.cfg.ProjectID, cloud, since)
	if err != nil {
		return prepared, err
	}
	eligible := rows[:0]
	for _, row := range rows {
		updated, err := parseTime(row.Fields.Updated)
		if err != nil {
			return prepared, err
		}
		if cutoff == nil || !updated.Before(*cutoff) {
			eligible = append(eligible, row)
		}
	}
	batch, err := BuildImportBatch(s.cfg, site, eligible)
	if err != nil {
		return prepared, err
	}
	batch.ProjectID = binding.ProjectID
	name := project.Name
	if strings.TrimSpace(name) == "" {
		name = project.Key
	}
	if name != binding.DisplayName {
		if a.store == nil {
			return prepared, errors.New("refreshing a Jira binding requires a store")
		}
		prepared.Binding, err = a.store.RefreshIssueSyncBinding(ctx, db.IssueSyncBindingUpdateParams{BindingID: binding.ID, DisplayName: name, Config: binding.Config, StartedAt: &startedAt, BindingUpdatedAt: new(binding.UpdatedAt)})
		if err != nil {
			return prepared, err
		}
	}
	prepared.Batch = batch
	issuesync.ReportProgress(ctx, "issues", len(rows), len(rows))
	return prepared, nil
}

type session struct {
	*Client
	cfg Config
}

func (a *Adapter) session(b db.IssueSyncBinding) (*session, error) {
	c, err := DecodeConfig(b.Config)
	if err != nil || a.Client == nil || b.Provider != "jira" || c.BaseURL != a.Client.config.BaseURL || b.SourceKey != c.SourceKey() || b.RemoteID != c.ProjectID {
		return nil, errors.New("the Jira binding does not match daemon configuration")
	}
	return &session{a.Client.ForRun(), c}, nil
}

func (c *Client) serverInfo(ctx context.Context) (string, bool, string, error) {
	var info struct {
		ServerTime string `json:"serverTime"`
		BaseURL    string `json:"baseUrl"`
		Deployment string `json:"deploymentType"`
	}
	if err := c.request(ctx, "GET", "/rest/api/2/serverInfo", nil, &info, nil); err != nil {
		return "", false, "", err
	}
	site, err := config.CanonicalJiraBaseURL(info.BaseURL)
	if err != nil {
		site = c.config.BaseURL
	}
	if info.Deployment == "" {
		return "", false, "", errors.New("invalid Jira server information")
	}
	return site, info.Deployment == "Cloud", info.ServerTime, nil
}
