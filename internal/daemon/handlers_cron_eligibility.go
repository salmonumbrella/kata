package daemon

import (
	"context"
	"errors"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/uid"
)

func runtimeProject(ctx context.Context, cfg ServerConfig, projectID int64, id string) (db.Project, db.FederationBinding, error) {
	if !cron.ValidUID(id) {
		return db.Project{}, db.FederationBinding{}, api.NewError(400, "validation", "expected canonical uppercase ULID", "", nil)
	}
	p, err := activeProjectByID(ctx, cfg.DB, projectID)
	if err != nil {
		return p, db.FederationBinding{}, err
	}
	b, err := cfg.DB.FederationBindingByProject(ctx, p.ID)
	if errors.Is(err, db.ErrNotFound) {
		return p, db.FederationBinding{}, nil
	}
	if err != nil {
		return p, b, internalAPIError(err)
	}
	return p, b, nil
}

func runtimeAdmin(ctx context.Context, cfg ServerConfig, in api.CronRuntimeRequest) (db.Project, error) {
	if !projectDiagnosticOwnerAuthority(ctx) && !hostAccessGoverns(ctx) {
		return db.Project{}, runtimeDenied()
	}
	if _, ok := PrincipalFromContext(ctx); !ok && !ownerLocalTransport(ctx) {
		return db.Project{}, runtimeDenied()
	}
	p, b, err := runtimeProject(ctx, cfg, in.ProjectID, in.RuntimeUID)
	if err == nil && b.Role == db.FederationRoleSpoke {
		return p, eligibilityConflict("manage runtime grants on the owning root")
	}
	return p, err
}

// The caller never supplies an attribution field. In particular a direct
// enrollment identifies an installation account, not a user on the spoke.
func runtimeCaller(ctx context.Context, cfg ServerConfig, projectID int64, auth, op string) (context.Context, runtimeAuthority, error) {
	capability := "push"
	if op == "listCronCandidates" {
		capability = "pull"
		// Reading candidates requires project read access. Bootstrap can
		// inspect them even though it cannot perform attributed writes.
		principal, authenticated := PrincipalFromContext(ctx)
		// Self-authenticated routes bypass the ordinary keyless GET middleware.
		// Admit only the anonymous project scope, including on owner-local transport.
		if !authenticated && cfg.HostAccess == nil && cfg.InsecureReadonly && cfg.Auth.Token == "" && auth == "" {
			decision, _ := ctx.Value(projectAccessContextKey{}).(*ProjectAccessDecision)
			if decision == nil {
				return ctx, runtimeAuthority{}, projectAccessDenied()
			}
			decision.owner = false
			if err := decision.admitURLProject(ctx, projectID); err != nil {
				return ctx, runtimeAuthority{}, internalAPIError(err)
			}
			decision.ProjectUIDs = narrowProjectUIDs(decision.ProjectUIDs, decision.fixedUIDs)
			return db.WithAuthorizedProjects(withInsecureReadonlyRequest(ctx), decision.ProjectUIDs), runtimeAuthority{kind: "readonly"}, nil
		}
		if principal.Kind == PrincipalBootstrap || principal.Kind == PrincipalWebLocal {
			return ctx, runtimeAuthority{kind: string(principal.Kind)}, nil
		}
		if !authenticated && cfg.HostAccess == nil && cfg.Auth.RequireTokenIdentity && validLocalBearer(cfg.Auth.Token, auth) {
			return claimRequestContext(ctx, claimPrincipal{OwnerAuthority: true}), runtimeAuthority{kind: string(PrincipalBootstrap)}, nil
		}
	}
	ctx, who, err := resolveCapabilityPrincipal(ctx, cfg, projectID, auth, api.ClaimActionBody{}, federationTransportOperation(op), true, capability, false)
	if err != nil {
		return ctx, runtimeAuthority{}, err
	}
	if fed := who.Federation; fed != nil {
		if fed.ScopedProjectID != projectID || fed.RelayBindingUID != "" || fed.RelayProtocolVersion != 0 {
			return ctx, runtimeAuthority{}, federationCredentialDenied()
		}
		return ctx, runtimeEnrollment(fed.request.Enrollment), nil
	}
	a := runtimeAuthority{origin: cfg.DB.InstanceUID()}
	principal, ok := PrincipalFromContext(ctx)
	switch {
	case validLocalBearer(cfg.Auth.Token, auth) && !ok:
		a.kind = "static_token"
	case !ok && who.OwnerAuthority && ownerLocalTransport(ctx):
		a.kind = "owner"
	case principal.Kind == PrincipalStaticToken:
		a.kind = "static_token"
	case principal.Kind == PrincipalDBToken || principal.Kind == PrincipalTrustedProxy || validHostPrincipal(principal):
		a.kind = string(principal.Kind)
		a.actor = cronRequestAccess(ctx).Actor
		a.id = principal.TokenID
		if a.actor == "" || principal.Scope != nil {
			return ctx, a, runtimeDenied()
		}
	default:
		return ctx, a, runtimeDenied()
	}
	return ctx, a, nil
}

func runtimeTarget(ctx context.Context, cfg ServerConfig, a runtimeAuthority, projectID int64, id string) (db.Project, db.FederationBinding, error) {
	p, b, err := runtimeProject(ctx, cfg, projectID, id)
	if err != nil {
		return p, b, err
	}
	if a.kind == "enrollment" {
		if b.Role != db.FederationRoleHub || !b.Enabled {
			return p, b, runtimeDenied()
		}
		return p, b, nil
	}
	return p, b, checkRuntimeActor(ctx, cfg, p, a)
}

func (r *cronEligibility) handleReport(ctx context.Context, cfg ServerConfig, in api.RuntimeReporterRequest, c *cron.RuntimeConfirmation) (api.RuntimeAcknowledgement, error) {
	var out api.RuntimeAcknowledgement
	op := "getCronRuntimeGrant"
	if c != nil {
		op = "confirmCronRuntime"
	}
	ctx, a, err := runtimeCaller(ctx, cfg, in.ProjectID, in.Authorization, op)
	if err != nil {
		return out, err
	}
	p, b, err := runtimeTarget(ctx, cfg, a, in.ProjectID, in.RuntimeUID)
	if err != nil {
		return out, err
	}
	if c != nil {
		if err := c.Validate(); err != nil {
			return out, api.NewError(400, "validation", err.Error(), "", nil)
		}
	}
	if b.Role != db.FederationRoleSpoke {
		return r.report(ctx, cfg, p, in.RuntimeUID, a, c)
	}
	if a.actor != "" && a.actor != b.Actor {
		return out, runtimeDenied()
	}
	path := "/runtimes/" + in.RuntimeUID
	if c == nil {
		err = forwardRuntime(ctx, cfg, p, b, a, path+"/grant", nil, &out.RuntimeGrantInfo)
	} else {
		err = forwardRuntime(ctx, cfg, p, b, a, path+"/confirmation", c, &out)
	}
	if err != nil {
		return out, err
	}
	if out.ProjectUID != p.UID || out.RuntimeUID != in.RuntimeUID || !cron.ValidUID(out.Epoch) || !cron.ValidUID(out.Generation) || !cron.ValidRuntimeAdapter(out.Adapter) || out.ExecutionActor == "" ||
		c != nil && (out.Sequence != c.Sequence || out.Epoch != c.Epoch || out.Generation != c.Generation || out.Adapter != c.Adapter || out.Active != c.Active || out.ConfirmedAt.IsZero() || out.ExpiresAt.IsZero()) {
		return out, cronForwardUnavailable("invalid root acknowledgement")
	}
	return out, nil
}

func registerCronEligibilityHandlers(h huma.API, cfg ServerConfig) {
	epoch, err := uid.New()
	if err != nil {
		panic(err)
	}
	r := &cronEligibility{epoch: epoch, clock: cfg.CronRuntimes.clock, limit: defaultMaxRuntimes, grants: map[cronRuntimeKey]runtimeGrant{}}
	base := "/api/v1/projects/{project_id}/cron"
	path := base + "/runtimes/{runtime_uid}"
	huma.Register(h, huma.Operation{OperationID: "grantCronRuntime", Method: http.MethodPut, Path: path + "/grant", MaxBodyBytes: cron.RuntimeBeatLimit}, func(ctx context.Context, in *api.GrantCronRuntimeRequest) (*api.RuntimeGrantResponse, error) {
		p, err := runtimeAdmin(ctx, cfg, in.CronRuntimeRequest)
		if err != nil {
			return nil, err
		}
		return r.change(ctx, cfg, p, in.RuntimeUID, &in.Body)
	})
	huma.Register(h, huma.Operation{OperationID: "revokeCronRuntime", Method: http.MethodDelete, Path: path + "/grant"}, func(ctx context.Context, in *api.CronRuntimeRequest) (*struct{}, error) {
		p, err := runtimeAdmin(ctx, cfg, *in)
		if err != nil {
			return nil, err
		}
		_, err = r.change(ctx, cfg, p, in.RuntimeUID, nil)
		return nil, err
	})
	huma.Register(h, huma.Operation{OperationID: "getCronRuntimeGrant", Method: http.MethodGet, Path: path + "/grant"}, func(ctx context.Context, in *api.RuntimeReporterRequest) (*api.RuntimeGrantResponse, error) {
		ack, err := r.handleReport(ctx, cfg, *in, nil)
		if err != nil {
			return nil, err
		}
		return &api.RuntimeGrantResponse{Body: ack.RuntimeGrantInfo}, nil
	})
	huma.Register(h, huma.Operation{OperationID: "confirmCronRuntime", Method: http.MethodPut, Path: path + "/confirmation", MaxBodyBytes: 64 << 10}, func(ctx context.Context, in *api.ConfirmCronRuntimeRequest) (*api.ConfirmCronRuntimeResponse, error) {
		ack, err := r.handleReport(ctx, cfg, in.RuntimeReporterRequest, &in.Body)
		if err != nil {
			return nil, err
		}
		return &api.ConfirmCronRuntimeResponse{Body: ack}, nil
	})
	huma.Register(h, huma.Operation{OperationID: "listCronCandidates", Method: http.MethodGet, Path: base + "/jobs/{cron_uid}/candidates"}, func(ctx context.Context, in *api.CronCandidatesRequest) (*api.CronCandidatesResponse, error) {
		ctx, a, err := runtimeCaller(ctx, cfg, in.ProjectID, in.Authorization, "listCronCandidates")
		if err != nil {
			return nil, err
		}
		p, b, err := runtimeTarget(ctx, cfg, a, in.ProjectID, in.UID)
		if err != nil {
			return nil, err
		}
		if b.Role != db.FederationRoleSpoke {
			return r.candidates(ctx, cfg, p, in.UID)
		}
		out := &api.CronCandidatesResponse{}
		if err := forwardRuntime(ctx, cfg, p, b, a, "/jobs/"+in.UID+"/candidates", nil, &out.Body); err != nil {
			return nil, err
		}
		if out.Body.ProjectUID != p.UID || out.Body.JobUID != in.UID || !cron.ValidUID(out.Body.DefinitionEventUID) || out.Body.Coverage != "unknown" || out.Body.Candidates == nil {
			return nil, cronForwardUnavailable("invalid root candidate response")
		}
		return out, nil
	})
}
