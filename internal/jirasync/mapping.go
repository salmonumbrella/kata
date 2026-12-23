package jirasync

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/importlabels"
)

func parseTime(value string) (time.Time, error) {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.000-0700", "2006-01-02T15:04:05-0700"} {
		if at, err := time.Parse(layout, value); err == nil && at.Year() > 0 {
			return at.UTC().Truncate(time.Millisecond), nil
		}
	}
	return time.Time{}, errors.New("invalid Jira timestamp")
}

func userID(u *User) string {
	if u == nil {
		return ""
	}
	if u.AccountID != "" {
		return u.AccountID
	}
	return u.Key
}

func validUserID(id string) bool {
	if len(id) > 255 || !utf8.ValidString(id) {
		return false
	}
	return strings.IndexFunc(id, unicode.IsControl) < 0
}

// BuildImportBatch validates the observations.
func BuildImportBatch(c Config, site string, rows []Issue) (db.ImportBatchParams, error) {
	if _, err := EncodeConfig(c); err != nil {
		return db.ImportBatchParams{}, err
	}
	batch := db.ImportBatchParams{Source: c.SourceKey(), Actor: "jira-sync", ReconcileLabelsForUnchanged: map[string][]string{}, Items: make([]db.ImportItem, 0, len(rows))}
	size := 0
	seen := map[string]bool{}
	for _, row := range rows {
		if !numericID.MatchString(row.ID) || seen[row.ID] || row.Fields.Project.ID != c.ProjectID || !projectSelector.MatchString(row.Key) {
			return db.ImportBatchParams{}, errors.New("invalid Jira issue identity")
		}
		seen[row.ID] = true
		created, err := parseTime(row.Fields.Created)
		if err != nil {
			return db.ImportBatchParams{}, err
		}
		updated, err := parseTime(row.Fields.Updated)
		if err != nil || updated.Before(created) {
			return db.ImportBatchParams{}, errors.New("invalid Jira issue timestamps")
		}
		if row.Fields.Summary == nil || !utf8.ValidString(*row.Fields.Summary) || strings.ContainsRune(*row.Fields.Summary, '\x00') {
			return db.ImportBatchParams{}, errors.New("invalid Jira issue summary")
		}
		title := *row.Fields.Summary
		if strings.TrimSpace(title) == "" {
			title = "(untitled)"
		}
		body := ""
		if row.Fields.Description != nil {
			body = *row.Fields.Description
		}
		if len(body) > 1<<20 || !utf8.ValidString(body) || strings.ContainsRune(body, '\x00') {
			return db.ImportBatchParams{}, errors.New("invalid Jira description")
		}
		body += "\n---\nImported from Jira: " + site + "/browse/" + url.PathEscape(row.Key)
		item := db.ImportItem{ExternalID: "issue:" + row.ID, Title: title, Body: body, Author: "jira-unknown", Status: "open", CreatedAt: created, UpdatedAt: updated}
		if !validUserID(userID(row.Fields.Creator)) || !validUserID(userID(row.Fields.Assignee)) {
			return db.ImportBatchParams{}, errors.New("invalid Jira user identity")
		}
		if id := userID(row.Fields.Creator); id != "" {
			item.Author = "jira:" + id
		}
		if id := userID(row.Fields.Assignee); id != "" {
			item.Owner = new("jira:" + id)
		}
		statusID := row.Fields.Status.ID
		if statusID == "" {
			return db.ImportBatchParams{}, errors.New("missing Jira status ID")
		}
		if len(statusID) > 128 || !utf8.ValidString(statusID) || strings.TrimSpace(statusID) != statusID || strings.IndexFunc(statusID, unicode.IsControl) >= 0 {
			return db.ImportBatchParams{}, errors.New("invalid Jira status ID")
		}
		if row.Fields.Status.closed() {
			item.Status = "closed"
			item.ClosedReason = new("done")
			item.ClosedAt = new(updated)
		}
		if c.TitlePrefix {
			item.Title = "[Jira " + row.Key + "] " + title
		} else {
			item.Labels = importlabels.AppendNormalized(nil, map[string]struct{}{}, "jira")
		}
		batch.ReconcileLabelsForUnchanged[item.ExternalID] = item.Labels
		raw, err := json.Marshal(item)
		size += len(raw)
		if err != nil || size > 64<<20 {
			return db.ImportBatchParams{}, errors.New("Jira import exceeds 64 MiB")
		}
		batch.Items = append(batch.Items, item)
	}
	if err := db.ValidateImportBatch(batch); err != nil {
		return db.ImportBatchParams{}, fmt.Errorf("invalid Jira import batch: %w", err)
	}
	return batch, nil
}
