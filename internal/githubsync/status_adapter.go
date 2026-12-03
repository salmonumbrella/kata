package githubsync

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"time"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/issuesync"
)

func (a *adapter) OpenStatus(ctx context.Context, b db.IssueSyncBinding, _ time.Time) (issuesync.StatusRun, error) {
	c, err := DecodeConfig(b.Config)
	if err != nil {
		return nil, err
	}
	if b.Provider != "github" {
		return nil, fmt.Errorf("github status requires a GitHub binding")
	}
	fetcher, err := a.fetcherForBinding(ctx, c.Binding())
	if err != nil {
		return nil, err
	}
	status, ok := fetcher.(StatusSession)
	if !ok {
		return nil, nil
	}
	locatorSession, _ := fetcher.(StatusLocatorSession)
	return &githubStatusRun{session: status, config: c, locators: locatorSession}, nil
}

type githubStatusRun struct {
	session    StatusSession
	config     Config
	locators   StatusLocatorSession
	prefetched map[string]StatusResult
}

// ResolveStatusLink verifies one existing GitHub issue without entering the
// content importer. GitHub's canonical external identity is numeric issue ID,
// so a bounded locator page resolves the REST issue number used by status API.
func ResolveStatusLink(ctx context.Context, fetcher Fetcher, binding db.IssueSyncBinding, externalID string) (issuesync.StatusLinkResolution, error) {
	config, err := DecodeConfig(binding.Config)
	if err != nil {
		return issuesync.StatusLinkResolution{}, err
	}
	if binding.Provider != "github" {
		return issuesync.StatusLinkResolution{}, fmt.Errorf("github status requires a GitHub binding")
	}
	session, err := (&adapter{config: RunnerConfig{Fetcher: fetcher}}).fetcherForBinding(ctx, config.Binding())
	if err != nil {
		return issuesync.StatusLinkResolution{}, err
	}
	status, ok := session.(StatusSession)
	if !ok {
		return issuesync.StatusLinkResolution{}, fmt.Errorf("GitHub session does not support status synchronization")
	}
	locatorSession, ok := session.(StatusLocatorSession)
	if !ok {
		return issuesync.StatusLinkResolution{}, fmt.Errorf("GitHub session does not support issue lookup")
	}
	for page := 1; page > 0; {
		rows, next, err := locatorSession.StatusLocators(ctx, config, page)
		if err != nil {
			return issuesync.StatusLinkResolution{}, err
		}
		for _, row := range rows {
			if row.ExternalID != externalID && !slices.Contains(row.LegacyExternalIDs, externalID) {
				continue
			}
			mapping := db.IssueStatusMapping{Mapping: db.ImportMapping{ExternalID: externalID}, State: db.IssueStatusState{RemoteLocator: strconv.Itoa(row.Number)}}
			return issuesync.ResolveExistingStatus(ctx, &githubStatusRun{session: status, config: config}, mapping, binding.SourceKey, externalID)
		}
		page = next
	}
	return issuesync.StatusLinkResolution{}, fmt.Errorf("GitHub issue %q was not found", externalID)
}

func statusMappingNumber(m db.IssueStatusMapping) (int, error) {
	number, err := strconv.Atoi(m.State.RemoteLocator)
	if err != nil || number <= 0 || strconv.Itoa(number) != m.State.RemoteLocator {
		return 0, &issuesync.StatusError{Message: "GitHub issue API locator is not yet available", Blocked: true}
	}
	return number, nil
}
func (r *githubStatusRun) PrefetchStatuses(ctx context.Context, mappings []db.IssueStatusMapping) {
	batch, ok := r.session.(StatusBatchSession)
	if !ok {
		return
	}
	targets := make([]StatusLocator, 0, len(mappings))
	for _, m := range mappings {
		if number, err := statusMappingNumber(m); err == nil {
			targets = append(targets, StatusLocator{ExternalID: m.Mapping.ExternalID, Number: number})
		}
	}
	r.prefetched = batch.ReadStatuses(ctx, r.config, targets)
}

func (r *githubStatusRun) ReadStatus(ctx context.Context, m db.IssueStatusMapping) (issuesync.StatusObservation, error) {
	if result, ok := r.prefetched[m.Mapping.ExternalID]; ok {
		return result.Observation, result.Err
	}
	number, err := statusMappingNumber(m)
	if err != nil {
		return issuesync.StatusObservation{}, err
	}
	return r.session.ReadStatus(ctx, r.config, m.Mapping.ExternalID, number)
}
func (r *githubStatusRun) WriteStatus(ctx context.Context, m db.IssueStatusMapping, desired string, admit func() error) (issuesync.StatusObservation, error) {
	number, err := statusMappingNumber(m)
	if err != nil {
		return issuesync.StatusObservation{}, err
	}
	return r.session.WriteStatus(ctx, r.config, m.Mapping.ExternalID, number, desired, admit)
}

var _ issuesync.StatusAdapter = (*adapter)(nil)

func (r *githubStatusRun) Locators(ctx context.Context, page int) ([]db.IssueStatusLocator, int, error) {
	if r.locators == nil {
		return nil, 0, nil
	}
	rows, next, err := r.locators.StatusLocators(ctx, r.config, page)
	if err != nil {
		return nil, 0, err
	}
	locators := make([]db.IssueStatusLocator, 0, len(rows))
	for _, row := range rows {
		locators = append(locators, db.IssueStatusLocator{ExternalID: row.ExternalID, LegacyExternalIDs: row.LegacyExternalIDs, Locator: strconv.Itoa(row.Number)})
	}
	return locators, next, nil
}
