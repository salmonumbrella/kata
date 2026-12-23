package config

import (
	"errors"
	"net/url"
	"strings"
)

// JiraSyncConfig contains daemon-owned connection and credential selectors.
type JiraSyncConfig struct {
	BaseURL  string `toml:"base_url"`
	UserEnv  string `toml:"user_env"`
	TokenEnv string `toml:"token_env"`
}

// CanonicalJiraBaseURL preserves a safe installation context path.
func CanonicalJiraBaseURL(value string) (string, error) {
	value = strings.TrimSpace(value)
	u, err := url.Parse(value)
	if err != nil || u.User != nil || u.Opaque != "" || u.RawQuery != "" || u.ForceQuery || strings.Contains(value, "#") || strings.Contains(u.EscapedPath(), "%") {
		return "", errors.New("invalid Jira base URL")
	}
	for segment := range strings.SplitSeq(u.Path, "/") {
		if segment == "." || segment == ".." || strings.Contains(segment, "\\") {
			return "", errors.New("invalid Jira context path")
		}
	}
	origin, err := CanonicalPlaneOrigin(u.Scheme + "://" + u.Host)
	if err != nil {
		return "", errors.New("invalid Jira base URL")
	}
	return origin + strings.TrimRight(u.Path, "/"), nil
}

// NormalizeJiraSyncConfig validates connection settings without reading secrets.
func NormalizeJiraSyncConfig(c JiraSyncConfig) (JiraSyncConfig, error) {
	if c.BaseURL == "" {
		if c.UserEnv != "" || c.TokenEnv != "" {
			return JiraSyncConfig{}, errors.New("jira_sync.base_url is required when Jira sync is configured")
		}
		return c, nil
	}
	var err error
	c.BaseURL, err = CanonicalJiraBaseURL(c.BaseURL)
	if err != nil {
		return JiraSyncConfig{}, err
	}
	if c.TokenEnv == "" {
		c.TokenEnv = "KATA_JIRA_TOKEN"
	}
	if c.UserEnv == "" {
		c.UserEnv = "KATA_JIRA_USER"
	}
	if !environmentNamePattern.MatchString(c.TokenEnv) || !environmentNamePattern.MatchString(c.UserEnv) {
		return JiraSyncConfig{}, errors.New("invalid Jira credential environment selector")
	}
	if c.TokenEnv == c.UserEnv {
		return JiraSyncConfig{}, errors.New("the Jira username and token selectors must differ")
	}
	return c, nil
}
