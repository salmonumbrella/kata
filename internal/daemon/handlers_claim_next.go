package daemon

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/pagination"
)

func registerClaimNext(humaAPI huma.API, cfg ServerConfig) {
	huma.Register(humaAPI, huma.Operation{
		OperationID: "claimNextIssue",
		Method:      http.MethodPost,
		Path:        "/api/v1/projects/{project_id}/actions/claim-next",
	}, func(ctx context.Context, in *api.ClaimNextRequest) (*api.ClaimNextResponse, error) {
		ctx, err := authorizeHostProjectScope(ctx, []int64{in.ProjectID}, nil, false)
		if err != nil {
			return nil, err
		}
		if _, err := activeProjectByID(ctx, cfg.DB, in.ProjectID); err != nil {
			return nil, err
		}
		actor, err := attributedActor(ctx, in.Body.Actor)
		if err != nil {
			return nil, err
		}
		p := db.ClaimNextReadyParams{
			ProjectID: in.ProjectID, Actor: strings.TrimSpace(actor), TTL: time.Duration(in.Body.TTLSeconds) * time.Second,
			Labels: normalizePageStrings(in.Body.Labels, true), ExcludeLabels: normalizePageStrings(in.Body.ExcludeLabels, true),
			DefaultTimezone: cfg.defaultTimezone(),
			IdempotencyKey:  in.IdempotencyKey,
		}
		if slices.ContainsFunc(slices.Concat(p.Labels, p.ExcludeLabels), func(label string) bool { return !db.ValidLabel(label) }) {
			return nil, api.NewError(400, "validation", invalidLabelMessage, "", nil)
		}
		if p.IdempotencyKey != "" {
			p.Fingerprint = claimNextFingerprint(ctx, p)
		}
		result, err := cfg.DB.ClaimNextReady(ctx, p)
		if errors.Is(err, db.ErrClaimNextUnsupported) {
			return nil, claimNextUnsupported()
		}
		if errors.Is(err, db.ErrNotFound) {
			return nil, api.NewError(404, "project_not_found", "project not found", "", nil)
		}
		if err != nil {
			return nil, internalAPIError(err)
		}
		if result.Mismatch {
			return nil, api.NewError(409, "idempotency_mismatch", "idempotency key matched a different claim-next request", "use a fresh key or repeat the original request", nil)
		}
		if len(result.Events) > 0 {
			cfg.Publish().EventsByProject(result.Events)
		}
		if result.ReplayUID != "" {
			issue, err := cfg.DB.IssueByUID(ctx, result.ReplayUID, db.IncludeDeletedNo)
			if errors.Is(err, db.ErrNotFound) || (err == nil && issue.ProjectID != in.ProjectID) {
				return nil, api.NewError(404, "issue_not_found", "issue not found", "", nil)
			}
			if err != nil {
				return nil, internalAPIError(err)
			}
			result.Issue = &issue
		}
		out := &api.ClaimNextResponse{}
		out.Body.Reused = result.Reused
		if result.Issue != nil {
			issues, err := hydrateIssueOuts(ctx, cfg.DB, p.DefaultTimezone, p.ProjectID, []db.Issue{*result.Issue})
			if err != nil {
				return nil, internalAPIError(err)
			}
			addIssueWebURLs(cfg, issues)
			out.Body.Issue = &issues[0]
		}
		return out, nil
	})
}

func claimNextUnsupported() error {
	return api.NewError(409, "claim_next_unsupported", db.ErrClaimNextUnsupported.Error(), "", nil)
}

func claimNextFingerprint(ctx context.Context, p db.ClaimNextReadyParams) string {
	var subject string
	if principal, ok := PrincipalFromContext(ctx); ok && principal.Kind == PrincipalHost {
		subject = principal.Subject
	}
	return pagination.Fingerprint(struct {
		Actor, HostSubject    string
		TTLSeconds            int64
		Labels, ExcludeLabels []string
	}{p.Actor, subject, int64(p.TTL / time.Second), p.Labels, p.ExcludeLabels})
}
