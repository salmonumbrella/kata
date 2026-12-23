// Package jirasync imports Jira projects through daemon-owned credentials.
package jirasync

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/httpurl"
	"go.kenn.io/kata/internal/issuesync"
)

var numericID = regexp.MustCompile(`^[0-9]+$`)
var projectSelector = regexp.MustCompile(`^[A-Za-z0-9_-]{1,255}$`)

// ErrCredentialsUnavailable indicates that daemon credentials are unavailable.
var ErrCredentialsUnavailable = errors.New("no Jira credentials available")

// ErrInvalidProjectSelector indicates an invalid Jira project selector.
var ErrInvalidProjectSelector = errors.New("invalid Jira project selector")

// Client reads Jira using credentials selected by the daemon.
type Client struct {
	config config.JiraSyncConfig
	lookup func(string) (string, bool)
	http   *http.Client
}

// NewClient pins credentials to the configured installation and refuses redirects.
func NewClient(cfg config.JiraSyncConfig, lookup func(string) (string, bool)) (*Client, error) {
	cfg, err := config.NormalizeJiraSyncConfig(cfg)
	if err != nil || cfg.BaseURL == "" {
		return nil, errors.New("invalid Jira daemon configuration")
	}
	if lookup == nil {
		lookup = os.LookupEnv
	}
	return &Client{config: cfg, lookup: lookup, http: &http.Client{Transport: httpurl.TransportFor(cfg.BaseURL), Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

// ForRun captures credentials once so a scan cannot change principals mid-run.
func (c *Client) ForRun() *Client {
	token, tokenOK := c.lookup(c.config.TokenEnv)
	user, userOK := c.lookup(c.config.UserEnv)
	snapshot := *c
	snapshot.lookup = func(name string) (string, bool) {
		if name == c.config.TokenEnv {
			return token, tokenOK
		}
		if name == c.config.UserEnv {
			return user, userOK
		}
		return "", false
	}
	return &snapshot
}

// Project is the stable identity and display name returned by Jira.
type Project struct {
	ID   string `json:"id"`
	Key  string `json:"key"`
	Name string `json:"name"`
}

// User contains stable identities returned by Cloud or self-managed Jira.
type User struct {
	AccountID string `json:"accountId"`
	Key       string `json:"key"`
}

// Issue contains the fields required for an import observation.
type Issue struct {
	ID     string `json:"id"`
	Key    string `json:"key"`
	Fields struct {
		Project struct {
			ID string `json:"id"`
		} `json:"project"`
		Summary     *string `json:"summary"`
		Description *string `json:"description"`
		Created     string  `json:"created"`
		Updated     string  `json:"updated"`
		Status      Status  `json:"status"`
		Creator     *User   `json:"creator"`
		Assignee    *User   `json:"assignee"`
	} `json:"fields"`
}

func (c *Client) request(ctx context.Context, method, path string, body any, out any, admit func() error) error {
	token, ok := c.lookup(c.config.TokenEnv)
	if !ok || strings.TrimSpace(token) == "" || strings.ContainsAny(token, "\r\n\x00") {
		return ErrCredentialsUnavailable
	}
	var data io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return errors.New("cannot encode Jira request")
		}
		data = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.config.BaseURL+path, data)
	if err != nil {
		return errors.New("invalid Jira request")
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if user, ok := c.lookup(c.config.UserEnv); ok && user != "" {
		if strings.TrimSpace(user) == "" || strings.ContainsAny(user, "\r\n\x00:") {
			return ErrCredentialsUnavailable
		}
		req.SetBasicAuth(user, token)
	} else {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	write := admit != nil
	ctx, sent := issuesync.TrackRequestWrite(ctx)
	if write {
		if err := admit(); err != nil {
			return err
		}
	}
	resp, err := c.http.Do(req.WithContext(ctx))
	if err != nil {
		if ctx.Err() != nil && !(write && sent()) {
			return ctx.Err()
		}
		return &issuesync.StatusError{Message: "Jira request failed", Ambiguous: write && sent()}
	}
	defer func() { _ = resp.Body.Close() }()
	code := resp.StatusCode
	if code < 200 || code >= 300 {
		retry, _ := httpurl.RetryAfterWait(resp.Header.Get("Retry-After"), time.Now())
		return &issuesync.StatusError{Message: fmt.Sprintf("Jira request failed (HTTP %d)", code), HTTPStatus: code, RetryAfter: retry, AuthFailure: code == 401 || code == 403, Blocked: code < 500 && code != 409 && code != 429, Ambiguous: write && code >= 500}
	}
	if out == nil || code == 204 {
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, (8<<20)+1))
	if err != nil || len(raw) > 8<<20 {
		return errors.New("invalid or oversized Jira response")
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return errors.New("invalid Jira response")
	}
	return nil
}

// Project resolves a project key or ID without following remote-provided URLs.
func (c *Client) Project(ctx context.Context, selector string) (Project, error) {
	if !projectSelector.MatchString(selector) {
		return Project{}, ErrInvalidProjectSelector
	}
	var project Project
	if err := c.request(ctx, http.MethodGet, "/rest/api/2/project/"+url.PathEscape(selector), nil, &project, nil); err != nil {
		return Project{}, err
	}
	if !numericID.MatchString(project.ID) || !projectSelector.MatchString(project.Key) {
		return Project{}, errors.New("invalid Jira project identity")
	}
	return project, nil
}

// Issues reads project changes before the caller imports any observations.
func (c *Client) Issues(ctx context.Context, projectID string, cloud bool, since *time.Time) ([]Issue, error) {
	if !numericID.MatchString(projectID) {
		return nil, errors.New("invalid Jira project ID")
	}
	var issues []Issue
	seen, tokens := map[string]bool{}, map[string]bool{}
	token := ""
	offset := 0
	totalBytes := 0
	jql := "project = " + projectID
	if since != nil {
		jql += fmt.Sprintf(" AND updated >= %d", max(0, since.UnixMilli()))
	}
	jql += " ORDER BY id ASC"
	for {
		body := map[string]any{"jql": jql, "maxResults": 100, "fields": []string{"project", "summary", "description", "created", "updated", "status", "creator", "assignee"}}
		path := "/rest/api/2/search/jql"
		if cloud {
			if token != "" {
				body["nextPageToken"] = token
			}
		} else {
			path = "/rest/api/2/search"
			body["startAt"] = offset
		}
		var page struct {
			Issues *[]Issue `json:"issues"`
			Last   *bool    `json:"isLast"`
			Token  string   `json:"nextPageToken"`
			Start  *int     `json:"startAt"`
			Total  *int     `json:"total"`
			Max    *int     `json:"maxResults"`
		}
		if err := c.request(ctx, http.MethodPost, path, body, &page, nil); err != nil {
			return nil, err
		}
		if page.Issues == nil {
			return nil, errors.New("missing Jira issues array")
		}
		encoded, err := json.Marshal(page.Issues)
		if err != nil {
			return nil, errors.New("invalid Jira issues")
		}
		totalBytes += len(encoded)
		if totalBytes > 64<<20 {
			return nil, errors.New("the Jira collection exceeds size limit")
		}
		// Offset searches can shift when earlier matches disappear.
		if !cloud && offset > 0 && (len(*page.Issues) < 2 || (*page.Issues)[0].ID != issues[len(issues)-1].ID) {
			return nil, errors.New("Jira search page shifted or made no progress")
		}
		for _, item := range *page.Issues {
			if !numericID.MatchString(item.ID) || item.Fields.Project.ID != projectID {
				return nil, errors.New("invalid Jira issue identity")
			}
			if seen[item.ID] {
				continue
			}
			seen[item.ID] = true
			issues = append(issues, item)
		}
		if cloud {
			if page.Last != nil && *page.Last && page.Token != "" {
				return nil, errors.New("inconsistent Jira pagination")
			}
			if page.Last != nil && !*page.Last && page.Token == "" {
				return nil, errors.New("missing Jira page token")
			}
			if page.Token == "" {
				return issues, nil
			}
			if tokens[page.Token] {
				return nil, errors.New("missing or repeated Jira page token")
			}
			tokens[page.Token] = true
			token = page.Token
		} else {
			if page.Start == nil || page.Total == nil || page.Max == nil || *page.Start != offset || *page.Max <= 0 || *page.Total < 0 {
				return nil, errors.New("incomplete Jira pagination")
			}
			if len(*page.Issues) > *page.Max || offset+len(*page.Issues) > *page.Total {
				return nil, errors.New("inconsistent Jira pagination")
			}
			offset += len(*page.Issues)
			if offset >= *page.Total {
				return issues, nil
			}
			if len(*page.Issues) < 2 {
				return nil, errors.New("incomplete Jira page")
			}
			offset-- // Recheck the last row on the next page.
		}
	}
}
