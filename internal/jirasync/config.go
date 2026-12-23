package jirasync

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/issuesync"
)

// Config holds a non-secret binding identity.
type Config struct {
	StatusSync     string `json:"status_sync"`
	TitlePrefix    bool   `json:"title_prefix"`
	Resolution     string `json:"resolution,omitempty"`
	Since          string `json:"since,omitempty"`
	IssueTypeID    string `json:"issue_type_id,omitempty"`
	ClosedStatusID string `json:"closed_status_id,omitempty"`
	OpenStatusID   string `json:"open_status_id,omitempty"`

	BaseURL   string `json:"base_url"`
	ProjectID string `json:"project_id"`
}

// SourceKey separates imports from different installations and projects.
func (c Config) SourceKey() string { return "jira:" + c.BaseURL + "/" + c.ProjectID }

// EncodeConfig validates and serializes the public binding configuration.
func EncodeConfig(c Config) (jsontext.Value, error) {
	base, err := config.CanonicalJiraBaseURL(c.BaseURL)
	if err != nil || !numericID.MatchString(c.ProjectID) {
		return nil, errors.New("invalid Jira binding config")
	}
	if c.StatusSync == "" {
		c.StatusSync = "one-way"
	}
	if c.StatusSync != "one-way" && c.StatusSync != "two-way" {
		return nil, errors.New("invalid Jira status mode")
	}
	for _, id := range []string{c.IssueTypeID, c.ClosedStatusID, c.OpenStatusID} {
		if id != "" && !numericID.MatchString(id) {
			return nil, errors.New("invalid Jira selector ID")
		}
	}
	c.BaseURL = base
	return json.Marshal(c)
}

// DecodeConfig accepts only supported public binding fields.
func DecodeConfig(raw jsontext.Value) (Config, error) {
	public, err := db.PublicIssueSyncConfig(raw)
	if err != nil {
		return Config{}, errors.New("invalid Jira binding config")
	}
	var c Config
	if err := json.Unmarshal(public, &c, json.RejectUnknownMembers(true)); err != nil {
		return Config{}, errors.New("invalid Jira binding config")
	}
	canonical, err := EncodeConfig(c)
	if err != nil {
		return Config{}, err
	}
	if err := json.Unmarshal(canonical, &c); err != nil {
		return Config{}, errors.New("invalid Jira binding config")
	}
	return c, nil
}

func optionID(choices []option, value string) (string, bool) {
	for _, choice := range choices {
		if choice.ID == value {
			return value, true
		}
	}
	id := ""
	for _, choice := range choices {
		if choice.Name == value {
			if id != "" && id != choice.ID {
				return "", false
			}
			id = choice.ID
		}
	}
	return id, true
}

// ResolveOptions translates names to stable IDs. A project without Task can
// still import and transition issues until a publish type is selected.
func (c *Client) ResolveOptions(ctx context.Context, cfg Config, options map[string]string) (Config, error) {
	type issueType struct {
		option
		Statuses []Status `json:"statuses"`
	}
	var types []issueType
	if err := c.request(ctx, "GET", "/rest/api/2/project/"+cfg.ProjectID+"/statuses", nil, &types, nil); err != nil {
		if _, ok := errors.AsType[*issuesync.StatusError](err); !ok {
			err = &issuesync.StatusError{Message: "Jira project statuses lookup failed", Cause: err}
		}
		return cfg, err
	}
	var kinds, open, closed []option
	for _, kind := range types {
		kinds = append(kinds, kind.option)
		for _, status := range kind.Statuses {
			if status.closed() {
				closed = append(closed, status.option)
			} else if status.Category.Key != "" {
				open = append(open, status.option)
			}
		}
	}
	for _, field := range []struct {
		key     string
		id      *string
		choices []option
	}{
		{"issue_type", &cfg.IssueTypeID, kinds}, {"closed_status", &cfg.ClosedStatusID, closed}, {"open_status", &cfg.OpenStatusID, open},
	} {
		value, explicit := options[field.key]
		optional := field.key == "issue_type" && !explicit && *field.id == ""
		if optional {
			value = "Task"
		}
		if value == "" {
			if explicit {
				*field.id = ""
			}
			continue
		}
		id, unique := optionID(field.choices, value)
		if !unique {
			return cfg, fmt.Errorf("ambiguous Jira %s, use an ID", field.key)
		}
		if id == "" && !optional {
			return cfg, fmt.Errorf("unknown Jira %s or wrong status category", field.key)
		}
		*field.id = id
	}
	return cfg, nil
}
