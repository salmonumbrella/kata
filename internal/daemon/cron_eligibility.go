package daemon

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/uid"
)

// A grant is the ordering fence. Expiry and withdrawal retain the last
// confirmation. Only revocation or a new generation can discard it.
type runtimeAuthority struct {
	kind          string
	id            int64
	actor, origin string
}

type runtimeGrant struct {
	reporter runtimeAuthority
	ack      api.RuntimeAcknowledgement
	last     cron.RuntimeConfirmation
}

type cronEligibility struct {
	mu     sync.Mutex
	epoch  string
	grants map[cronRuntimeKey]runtimeGrant
	clock  func() time.Time
	limit  int
}

func eligibilityConflict(message string) error {
	return api.NewError(409, "cron_confirmation_conflict", message, "Read the current grant and refresh the installation selection.", nil)
}

func runtimeDenied() error {
	return api.NewError(403, "cron_runtime_forbidden", "runtime reporting authority required", "", nil)
}

func runtimeEnrollment(e db.FederationEnrollment) runtimeAuthority {
	return runtimeAuthority{"enrollment", e.ID, e.Actor, e.SpokeInstanceUID}
}

func directRuntimeEnrollment(e db.FederationEnrollment, projectID int64) bool {
	return e.ProjectID != nil && *e.ProjectID == projectID && e.RelayBindingUID == "" &&
		e.RelayProtocolVersion == 0 && e.SpokeInstanceUID != "" && e.Actor != "" &&
		db.FederationEnrollmentAuthorizationMatches(e, e, projectID, "push")
}

func grantAuthority(ctx context.Context, cfg ServerConfig, p db.Project, g api.RuntimeGrant) (runtimeAuthority, error) {
	a := runtimeAuthority{kind: g.Reporter, id: g.ReporterID, actor: g.ReporterActor, origin: cfg.DB.InstanceUID()}
	if !cron.ValidRuntimeAdapter(g.Adapter) || db.ValidateTokenActor(g.ExecutionActor) != nil ||
		strings.TrimSpace(g.ExecutionActor) != g.ExecutionActor || len(g.ExecutionActor) > 256 {
		return a, api.NewError(400, "validation", "invalid execution actor or adapter", "", nil)
	}
	switch g.Reporter {
	case "enrollment":
		rows, err := cfg.DB.ListProjectFederationEnrollments(ctx, p.ID)
		if err != nil {
			return a, internalAPIError(err)
		}
		for _, e := range rows {
			if e.ID == a.id && a.actor == "" && directRuntimeEnrollment(e, p.ID) {
				return runtimeEnrollment(e), nil
			}
		}
	case "db_token":
		token, err := cfg.DB.APITokenByID(ctx, a.id)
		if err == nil && a.actor == "" && a.id > 0 && cfg.Auth.RequireTokenIdentity {
			a.actor = token.Actor
			return a, nil
		}
	case "trusted_proxy":
		if a.id == 0 && strings.TrimSpace(a.actor) != "" && len(a.actor) <= 256 {
			return a, nil
		}
	case "owner", "static_token":
		if a.id == 0 && a.actor == "" {
			return a, nil
		}
	}
	return a, runtimeDenied()
}

func checkRuntimeActor(ctx context.Context, cfg ServerConfig, p db.Project, a runtimeAuthority) error {
	if a.kind == "db_token" {
		token, err := cfg.DB.APITokenByID(ctx, a.id)
		if err != nil || token.Actor != a.actor || token.Scope != nil || token.RevokedAt != nil || token.ExpiresAt != nil && !time.Now().Before(*token.ExpiresAt) {
			return runtimeDenied()
		}
	}
	if a.actor != "" {
		allowed, err := cfg.DB.ProjectAccessibleToActor(ctx, a.actor, p.UID)
		if err != nil || !allowed {
			return runtimeDenied()
		}
	}
	return nil
}

// Rebuild the enrollment fence from live state. Never retain the bearer or
// the original request context beyond a request.
func checkRuntimeGrant(ctx context.Context, cfg ServerConfig, p db.Project, g runtimeGrant, reporting bool) error {
	if g.ack.ProjectUID != p.UID {
		return runtimeDenied()
	}
	// Run both membership checks inside the existing admission transaction.
	ctx = db.WithAdditionalTransactionFence(ctx, cfg.DB.ProjectAccessTransactionFence(g.ack.ExecutionActor, []string{p.UID}))
	if g.reporter.actor != "" {
		ctx = db.WithAdditionalTransactionFence(ctx, cfg.DB.ProjectAccessTransactionFence(g.reporter.actor, []string{p.UID}))
	}
	if g.reporter.kind == "db_token" {
		token, err := cfg.DB.APITokenByID(ctx, g.reporter.id)
		if err != nil || token.Actor != g.reporter.actor {
			return runtimeDenied()
		}
		ctx = db.WithAdditionalTransactionFence(ctx, db.ActorTokenTransactionFence(token))
	}
	// The confirmation handler already attached the live enrollment,
	// membership and host transaction fences. Rebuild them only when
	// inspecting the grant without that authenticated mutation.
	if g.reporter.kind == "enrollment" && !reporting {
		b, err := cfg.DB.FederationBindingByProject(ctx, p.ID)
		if err != nil || !b.Enabled || b.Role != db.FederationRoleHub {
			return runtimeDenied()
		}
		rows, err := cfg.DB.ListProjectFederationEnrollments(ctx, p.ID)
		if err != nil {
			return runtimeDenied()
		}
		i := slices.IndexFunc(rows, func(e db.FederationEnrollment) bool { return runtimeEnrollment(e) == g.reporter })
		if i < 0 || !directRuntimeEnrollment(rows[i], p.ID) {
			return runtimeDenied()
		}
		e := rows[i]
		ctx = db.WithAdditionalTransactionFence(ctx, cfg.DB.FederationEnrollmentTransactionFence(e, p.ID, "push"))
		if cfg.HostFederationAccess != nil {
			decision, err := cfg.HostFederationAccess.AuthorizeFederation(ctx, HostFederationAccessRequest{Enrollment: e, EnrollmentProjectUID: p.UID, Project: p, Capability: "push", Operation: federationTransportOperation("confirmCronRuntime")})
			if err != nil || decision.TransactionFence == nil {
				return runtimeDenied()
			}
			ctx = db.WithAdditionalTransactionFence(ctx, decision.TransactionFence)
		}
	}
	if err := cronForwardAdmission(ctx, cfg.DB, p.ID, p.UID); err != nil {
		return runtimeDenied()
	}
	return nil
}

func (r *cronEligibility) change(ctx context.Context, cfg ServerConfig, p db.Project, id string, grant *api.RuntimeGrant) (*api.RuntimeGrantResponse, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := cronRuntimeKey{p.ID, id}
	if grant == nil {
		if err := cronForwardAdmission(ctx, cfg.DB, p.ID, p.UID); err != nil {
			return nil, runtimeDenied()
		}
		delete(r.grants, key)
		return nil, nil
	}
	if _, exists := r.grants[key]; !exists && len(r.grants) >= r.limit {
		return nil, api.NewError(429, "cron_runtime_limit", "runtime grant capacity reached", "Revoke an unused grant.", nil)
	}
	reporter, err := grantAuthority(ctx, cfg, p, *grant)
	if err != nil {
		return nil, err
	}
	generation, err := uid.New()
	if err != nil {
		return nil, internalAPIError(err)
	}
	info := api.RuntimeGrantInfo{Epoch: r.epoch, Generation: generation, RuntimeUID: id, ProjectUID: p.UID, Adapter: grant.Adapter, ExecutionActor: grant.ExecutionActor}
	g := runtimeGrant{reporter: reporter, ack: api.RuntimeAcknowledgement{RuntimeGrantInfo: info}}
	if err := checkRuntimeGrant(ctx, cfg, p, g, false); err != nil {
		return nil, err
	}
	r.grants[key] = g
	return &api.RuntimeGrantResponse{Body: info}, nil
}

func (r *cronEligibility) report(ctx context.Context, cfg ServerConfig, p db.Project, id string, a runtimeAuthority, c *cron.RuntimeConfirmation) (api.RuntimeAcknowledgement, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := cronRuntimeKey{p.ID, id}
	g, ok := r.grants[key]
	if !ok || g.reporter != a {
		return api.RuntimeAcknowledgement{}, runtimeDenied()
	}
	if c != nil {
		if c.Epoch != r.epoch || c.Generation != g.ack.Generation || c.Adapter != g.ack.Adapter || c.Sequence < g.ack.Sequence {
			return api.RuntimeAcknowledgement{}, eligibilityConflict("stale or mismatched confirmation")
		}
		if c.Sequence == g.ack.Sequence {
			if c.Active != g.last.Active || c.IntervalSeconds != g.last.IntervalSeconds || !slices.Equal(c.Selections, g.last.Selections) {
				return api.RuntimeAcknowledgement{}, eligibilityConflict("sequence already used")
			}
		} else if err := checkRuntimeSelections(ctx, cfg, p, *c); err != nil {
			return api.RuntimeAcknowledgement{}, err
		}
	}
	if err := checkRuntimeGrant(ctx, cfg, p, g, c != nil); err != nil {
		return api.RuntimeAcknowledgement{}, err
	}
	if c == nil || c.Sequence == g.ack.Sequence {
		return g.ack, nil
	}
	now := r.clock().UTC()
	g.last = *c
	g.last.Selections = slices.Clone(c.Selections)
	g.ack.Sequence = c.Sequence
	g.ack.Active = c.Active
	g.ack.ConfirmedAt = now
	g.ack.ExpiresAt = now
	if c.Active {
		g.ack.ExpiresAt = runtimeExpiry(now, c.IntervalSeconds)
	}
	r.grants[key] = g
	return g.ack, nil
}

func (r *cronEligibility) candidates(ctx context.Context, cfg ServerConfig, p db.Project, id string) (*api.CronCandidatesResponse, error) {
	out := api.CronCandidates{ProjectUID: p.UID, JobUID: id, Coverage: "unknown", Candidates: []api.RuntimeAcknowledgement{}}
	policy, err := cronExecutionPolicy(ctx, cfg, p)
	if err != nil || policy.Replica {
		return nil, cronForwardUnavailable("root project binding unavailable")
	}
	current, adapter, err := currentRuntimeSelection(ctx, cfg, p, policy, id)
	if errors.Is(err, db.ErrNotFound) {
		return &api.CronCandidatesResponse{Body: out}, nil
	}
	if err != nil {
		return nil, internalAPIError(err)
	}
	// A project read can check many independent grants. Do not hold up
	// withdrawal or revocation while consulting storage or the host.
	r.mu.Lock()
	var matches []runtimeGrant
	now := r.clock()
	for k, g := range r.grants {
		if k.projectID == p.ID && g.ack.Active && now.Before(g.ack.ExpiresAt) &&
			(adapter == "" || adapter == g.ack.Adapter) && slices.Contains(g.last.Selections, current) {
			matches = append(matches, g)
		}
	}
	r.mu.Unlock()
	for _, g := range matches {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if checkRuntimeGrant(ctx, cfg, p, g, false) == nil {
			out.Candidates = append(out.Candidates, g.ack)
		}
	}
	r.mu.Lock()
	now = r.clock()
	out.Candidates = slices.DeleteFunc(out.Candidates, func(a api.RuntimeAcknowledgement) bool {
		latest := r.grants[cronRuntimeKey{p.ID, a.RuntimeUID}].ack
		return latest.Generation != a.Generation || latest.Sequence != a.Sequence || !now.Before(a.ExpiresAt)
	})
	r.mu.Unlock()
	slices.SortFunc(out.Candidates, func(a, b api.RuntimeAcknowledgement) int { return cmp.Compare(a.RuntimeUID, b.RuntimeUID) })
	return &api.CronCandidatesResponse{Body: out}, nil
}
