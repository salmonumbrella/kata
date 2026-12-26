package jirasync

import (
	"context"
	"errors"
	"strings"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/issuesync"
)

// OpenPublish validates the binding before publishing to Jira.
func (a *Adapter) OpenPublish(_ context.Context, b db.IssueSyncBinding) (issuesync.PublishSession, error) {
	s, err := a.session(b)
	if err != nil {
		return nil, issuesync.NewPublicationValidationError(issuesync.PublicationBindingInvalid)
	}
	return s, nil
}

func (s *session) Create(ctx context.Context, i db.Issue, admit func(context.Context) error) (db.IssuePublicationRemote, error) {
	var remote db.IssuePublicationRemote
	if s.cfg.IssueTypeID == "" {
		return remote, issuesync.NewPublicationValidationError(issuesync.PublicationJiraCreateInvalid)
	}
	fields := map[string]any{"project": map[string]string{"id": s.cfg.ProjectID}, "issuetype": map[string]string{"id": s.cfg.IssueTypeID}, "summary": i.Title, "description": i.Body}
	var created Issue
	err := s.request(ctx, "POST", "/rest/api/2/issue", map[string]any{"fields": fields}, &created, func() error { return admit(ctx) })
	if err != nil {
		if status, ok := errors.AsType[*issuesync.StatusError](err); ok && status.HTTPStatus >= 400 && status.HTTPStatus < 500 {
			switch status.HTTPStatus {
			case 401, 403:
				err = issuesync.NewPublicationValidationError(issuesync.PublicationWritePermissionRequired)
			case 429:
			// Keep the provider error so the publisher reports a failed dispatch.
			default:
				err = issuesync.NewPublicationValidationError(issuesync.PublicationJiraCreateInvalid)
			}
			return remote, &issuesync.DefinitiveCreateError{Cause: err}
		}
		return remote, err
	}
	if !numericID.MatchString(created.ID) {
		return remote, errors.New("missing created Jira issue ID")
	}
	remote.ExternalID = "issue:" + created.ID
	return remote, nil
}

func (s *session) ReadCreated(ctx context.Context, remote db.IssuePublicationRemote) (db.IssuePublicationRemote, error) {
	row, obs, err := s.read(ctx, strings.TrimPrefix(remote.ExternalID, "issue:"))
	if err != nil {
		return remote, err
	}
	site, _, _, err := s.serverInfo(ctx)
	if err != nil {
		return remote, err
	}
	return db.IssuePublicationRemote{ExternalID: "issue:" + row.ID, URL: site + "/browse/" + row.Key, Locator: row.ID, Status: obs.Status, RawStatus: obs.RawStatus, Version: obs.Version, SourceUpdatedAt: &obs.Version, ClosedReason: obs.ClosedReason}, nil
}
