package issueapi

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/teammate/selection"
	"go.kenn.io/kata/internal/tokenactor"
	"go.kenn.io/kata/internal/uid"
)

type authorizedCreate func(context.Context, *api.CreateIssueRequest, *api.KeyedCreateAuthority) (*api.MutationResponse, error)

func registerHubCreate(h huma.API, cfg httpd.Config, create authorizedCreate) {
	huma.Register(h, huma.Operation{OperationID: "createIssueViaHub", Method: http.MethodPost, Path: "/api/v1/projects/{project_id}/issues:via-hub", MaxBodyBytes: 64 << 10}, func(ctx context.Context, in *api.CreateIssueViaHubRequest) (*api.MutationResponse, error) {
		return forwardHubCreate(ctx, cfg, in)
	})
	huma.Register(h, huma.Operation{OperationID: "getKeyedCreateAuthority", Method: http.MethodGet, Path: "/api/v1/projects/{project_id}/federation/keyed-create"}, func(ctx context.Context, in *api.KeyedCreateAuthorityRequest) (*api.KeyedCreateAuthorityResponse, error) {
		ctx, authority, err := rootCreateAuthority(ctx, cfg, in.ProjectID, in.Authorization, "getKeyedCreateAuthority", in.Receipt)
		if err != nil {
			return nil, err
		}
		if err := rootReadProof(ctx, cfg.DB, authority); err != nil {
			return nil, rootDenied()
		}
		return &api.KeyedCreateAuthorityResponse{Body: authority}, nil
	})
	huma.Register(h, huma.Operation{OperationID: "createFederatedIssue", Method: http.MethodPost, Path: "/api/v1/projects/{project_id}/federation/issues:create-keyed", MaxBodyBytes: 64 << 10}, func(ctx context.Context, in *api.CreateFederatedIssueRequest) (*api.CreateFederatedIssueResponse, error) {
		ctx, a, err := rootCreateAuthority(ctx, cfg, in.ProjectID, in.Authorization, "createFederatedIssue", in.Body.Expected.PriorEventUID)
		if err != nil {
			return nil, err
		}
		if a != in.Body.Expected {
			return nil, rootDenied()
		}
		draft := in.Body.Issue
		if err := validateKeyedIssue(draft); err != nil {
			return nil, err
		}
		ctx = db.WithoutEventTeammate(ctx)
		if cfg.RootSigning != nil {
			ctx = db.WithRootAttribution(ctx, cfg.RootSigning.Signer(), a.Actor)
		}
		ctx = db.WithAdditionalTransactionFence(ctx, func(ctx context.Context, tx db.Transaction) error {
			return rootFence(ctx, tx, a)
		})
		request := &api.CreateIssueRequest{IdempotencyKey: draft.Key}
		request.ProjectID = a.ProjectID
		request.Body.Actor, request.Body.Title, request.Body.Body = a.Actor, draft.Title, draft.Body
		request.Body.Labels, request.Body.Priority = draft.Labels, draft.Priority
		out, err := create(ctx, request, &a)
		if err != nil {
			return nil, safeRootCreateError(err)
		}
		e := out.Body.Event
		if out.Body.Reused {
			e = out.Body.OriginalEvent
		}
		if e == nil || e.ProjectID != a.ProjectID || !validCreateEvent(*e, a.Identity(), out.Body.Issue.UID) || out.Body.Issue.ProjectID != a.ProjectID || out.Body.Issue.ProjectUID != a.ProjectUID {
			return nil, api.NewError(500, "create_outcome_unknown", "root receipt could not be verified", "", nil)
		}
		var payload struct {
			Key         string `json:"idempotency_key"`
			Fingerprint string `json:"idempotency_fingerprint"`
		}
		if json.Unmarshal([]byte(e.Payload), &payload) != nil || payload.Key != draft.Key || !compatibleKeyedFingerprint(draft, payload.Fingerprint) {
			return nil, api.NewError(500, "create_outcome_unknown", "root receipt is incomplete", "", nil)
		}
		return &api.CreateFederatedIssueResponse{Body: api.FederatedCreateReceipt{Authority: a.Identity(), IssueUID: out.Body.Issue.UID, EventUID: e.UID, ContentHash: e.ContentHash, Fingerprint: payload.Fingerprint, Reused: &out.Body.Reused}}, nil
	})
}

func rootDenied() error {
	return api.NewError(403, "hub_create_denied", "coordinated create is unavailable for this enrollment", "", nil)
}

func rootAllows(grants []config.KeyedCreateGrant, projectUID string, enrollmentID int64) bool {
	return uid.Valid(projectUID) && enrollmentID > 0 && slices.Contains(grants, config.KeyedCreateGrant{ProjectUID: projectUID, EnrollmentID: enrollmentID})
}

func rootCreateAuthority(ctx context.Context, cfg httpd.Config, projectID int64, auth, operation, prior string) (context.Context, api.KeyedCreateAuthority, error) {
	var a api.KeyedCreateAuthority
	if len(cfg.KeyedCreateGrants) == 0 || httpd.IssueScopeFromContext(ctx) != nil {
		return ctx, a, rootDenied()
	}
	if handle, _ := selection.FromRequest(ctx); handle != "" {
		return ctx, a, rootDenied()
	}
	ctx, p, err := httpd.AuthorizeFederationRequest(ctx, cfg, auth, projectID, "push", httpd.FederationTransportOperation(operation))
	if err != nil {
		return ctx, a, err
	}
	if !p.DirectKeyedCreateGrant(projectID) || tokenactor.Validate(p.Actor) != nil || !uid.Valid(p.SpokeInstanceUID) || p.SpokeInstanceUID == cfg.DB.InstanceUID() {
		return ctx, a, rootDenied()
	}
	if principal, ok := httpd.PrincipalFromContext(ctx); ok && (principal.Actor == "" || principal.Actor != p.Actor || principal.ReadOnly() || principal.Kind == httpd.PrincipalBootstrap) {
		return ctx, a, rootDenied()
	}
	if cfg.HostAccess != nil && cfg.HostFederationAccess == nil {
		return ctx, a, rootDenied()
	}
	project, err := httpd.ActiveProjectByID(ctx, cfg.DB, projectID)
	if err != nil || !rootAllows(cfg.KeyedCreateGrants, project.UID, p.EnrollmentID) {
		return ctx, a, rootDenied()
	}
	b, err := cfg.DB.FederationBindingByProject(ctx, projectID)
	if err != nil || b.ProjectID != projectID || b.Role != db.FederationRoleHub || !b.Enabled || b.RelayConfig != nil || b.HubProjectUID != project.UID || b.ReplayHorizonEventID <= 0 || !uid.Valid(cfg.DB.InstanceUID()) {
		return ctx, a, rootDenied()
	}
	a = api.KeyedCreateAuthority{Version: 1, ProjectID: projectID, ProjectUID: project.UID, RootUID: cfg.DB.InstanceUID(), SpokeUID: p.SpokeInstanceUID, EnrollmentID: p.EnrollmentID, Actor: p.Actor, Horizon: b.ReplayHorizonEventID}
	if prior != "" {
		if !uid.Valid(prior) {
			return ctx, a, rootDenied()
		}
		events, err := cfg.DB.EventsByUIDs(ctx, projectID, []string{prior})
		if err != nil || len(events) != 1 || events[0].IssueUID == nil || events[0].UID != prior || events[0].CreatedAt.Before(time.Now().Add(-idempotencyWindow)) || !validCreateEvent(events[0], a.Identity(), *events[0].IssueUID) {
			return ctx, a, rootDenied()
		}
		a.PriorEventUID, a.PriorHash = prior, events[0].ContentHash
	}
	return ctx, a, nil
}

func validateKeyedIssue(d api.KeyedIssue) error {
	if strings.TrimSpace(d.Key) == "" || len(d.Key) > 256 || strings.ContainsRune(d.Key, 0) {
		return api.NewError(400, "validation", "a nonblank key of at most 256 bytes is required", "", nil)
	}
	if err := validateIssueTitle(d.Title); err != nil {
		return err
	}
	return httpd.ValidatePriorityRange(d.Priority)
}

func compatibleKeyedFingerprint(d api.KeyedIssue, fp string) bool {
	return fp == db.Fingerprint(d.Title, d.Body, nil, d.Labels, nil, d.Priority, nil) || fp == db.FingerprintLegacy(d.Title, d.Body, nil, d.Labels, nil, d.Priority, nil)
}

func validCreateEvent(e db.Event, a api.KeyedCreateIdentity, issueUID string) bool {
	if e.Type != "issue.created" || e.ProjectUID != a.ProjectUID || e.OriginInstanceUID != a.RootUID || e.IssueUID == nil || *e.IssueUID != issueUID || !uid.Valid(issueUID) || !uid.Valid(e.UID) || !db.ValidReplayContentHash(e.ContentHash) {
		return false
	}
	_, _, err := db.ValidateRemoteEventContentHash(db.RemoteEventFromStored(e))
	return err == nil
}

func safeRootCreateError(err error) error {
	if e, ok := errors.AsType[*api.APIError](err); ok {
		switch e.Code {
		case "idempotency_mismatch", "idempotency_deleted", "duplicate_candidates":
			return api.NewError(409, e.Code, "root refused the keyed create", "", nil)
		case "hub_create_denied":
			return rootDenied()
		case "validation":
			return api.NewError(400, "validation", "root refused the issue fields", "", nil)
		}
	}
	return api.NewError(500, "create_outcome_unknown", "root create outcome could not be established", "", nil)
}
