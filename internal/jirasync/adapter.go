package jirasync

import (
	"context"
	"errors"
	"time"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/issuesync"
	"go.kenn.io/kata/internal/timeparse"
)

// Adapter prepares Jira observations for the shared import runner.
type Adapter struct{ Client *Client }

// NewRunner installs Jira preparation on the shared issue-sync lifecycle.
func NewRunner(cfg issuesync.RunnerConfig, client *Client) *issuesync.Runner {
	cfg.Adapter = &Adapter{Client: client}
	cfg.RunTimeout = 25 * time.Minute
	cfg.StaleLockTTL = 30 * time.Minute
	return issuesync.NewRunner(cfg)
}

// Provider identifies the Jira provider.
func (*Adapter) Provider() string { return "jira" }

// InitialPhase identifies the first sync phase.
func (*Adapter) InitialPhase() string { return "project" }

// Prepare collects Jira observations for import.
func (a *Adapter) Prepare(ctx context.Context, binding db.IssueSyncBinding, _ time.Time) (issuesync.Prepared, error) {
	prepared := issuesync.Prepared{Binding: binding}
	s, err := a.session(binding)
	if err != nil {
		return prepared, err
	}
	site, cloud, err := s.serverInfo(ctx)
	if err != nil {
		return prepared, err
	}
	since, err := timeparse.SyncSince("jira", s.cfg.Since)
	if err != nil {
		return prepared, err
	}
	if binding.LastCursorAt != nil {
		overlap := binding.LastCursorAt.Add(-2 * time.Minute)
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
		if since == nil || !updated.Before(*since) {
			eligible = append(eligible, row)
		}
	}
	batch, err := BuildImportBatch(s.cfg, site, eligible)
	if err != nil {
		return prepared, err
	}
	batch.ProjectID = binding.ProjectID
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
		return nil, errors.New("Jira binding does not match daemon configuration")
	}
	return &session{a.Client.ForRun(), c}, nil
}

func (c *Client) serverInfo(ctx context.Context) (string, bool, error) {
	var info struct {
		BaseURL    string `json:"baseUrl"`
		Deployment string `json:"deploymentType"`
	}
	if err := c.request(ctx, "GET", "/rest/api/2/serverInfo", nil, &info, nil); err != nil {
		return "", false, err
	}
	site, err := config.CanonicalJiraBaseURL(info.BaseURL)
	if err != nil || info.Deployment == "" {
		return "", false, errors.New("invalid Jira server information")
	}
	return site, info.Deployment == "Cloud", nil
}
