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
	reporter        runtimeAuthority
	ack             api.RuntimeAcknowledgement
	last            cron.RuntimeConfirmation
	projectRevision int64
	invalidations   uint64 // Revocation preserves the sequence, even before the first report.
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
	return e.ProjectID != nil && e.RelayBindingUID == "" &&
		e.RelayProtocolVersion == 0 && e.SpokeInstanceUID != "" && e.Actor != "" &&
		db.FederationEnrollmentAuthorizationMatches(e, e, projectID, "push")
}

func (es *runtimeEnrollments) grantAuthority(ctx context.Context, cfg ServerConfig, p db.Project, g api.RuntimeGrant) (runtimeAuthority, error) {
	a := runtimeAuthority{kind: g.Reporter, id: g.ReporterID, actor: g.ReporterActor, origin: cfg.DB.InstanceUID()}
	if !cron.ValidRuntimeAdapter(g.Adapter) || db.ValidateTokenActor(g.ExecutionActor) != nil ||
		strings.TrimSpace(g.ExecutionActor) != g.ExecutionActor || len(g.ExecutionActor) > 256 {
		return a, api.NewError(400, "validation", "invalid execution actor or adapter", "", nil)
	}
	switch g.Reporter {
	case "enrollment":
		e, err := es.lookup(ctx, cfg.DB, p.ID, a.id)
		if err != nil && !errors.Is(err, db.ErrNotFound) {
			return a, internalAPIError(err)
		}
		if err == nil && a.actor == "" {
			return runtimeEnrollment(e), nil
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

// Enrollment snapshots are scoped to one request and one project. Each
// matching grant still checks the live enrollment inside its transaction.
type runtimeEnrollments struct {
	byID map[int64]db.FederationEnrollment
	err  error
}

func (es *runtimeEnrollments) lookup(ctx context.Context, store db.Storage, projectID, id int64) (db.FederationEnrollment, error) {
	if es.byID == nil && es.err == nil {
		rows, err := store.ListProjectFederationEnrollments(ctx, projectID)
		es.err = err
		es.byID = make(map[int64]db.FederationEnrollment, len(rows))
		for _, e := range rows {
			es.byID[e.ID] = e
		}
	}
	if es.err != nil {
		return db.FederationEnrollment{}, es.err
	}
	e, ok := es.byID[id]
	if !ok || !directRuntimeEnrollment(e, projectID) {
		return e, db.ErrNotFound
	}
	return e, nil
}

var errRuntimeRevoked = errors.New("runtime authority revoked")

// Distinguish a denial of the grant itself from a failed reader fence or
// unavailable storage. Neither of the latter should erase a confirmation.
func runtimeGrantFence(ctx context.Context, fence db.TransactionFence) context.Context {
	return db.WithAdditionalTransactionFence(ctx, func(ctx context.Context, tx db.Transaction) error {
		err := fence(ctx, tx)
		if errors.Is(err, db.ErrNotFound) || errors.Is(err, db.ErrCronPermissionDenied) || errors.Is(err, ErrHostAccessDenied) {
			return errors.Join(errRuntimeRevoked, err)
		}
		return err
	})
}

func (es *runtimeEnrollments) checkRuntimeGrant(ctx context.Context, cfg ServerConfig, p db.Project, g runtimeGrant, reporting bool) error {
	if g.ack.ProjectUID != p.UID {
		return errRuntimeRevoked
	}
	ctx = runtimeGrantFence(ctx, cfg.DB.ProjectAccessTransactionFence(g.ack.ExecutionActor, []string{p.UID}))
	ctx = runtimeGrantFence(ctx, func(ctx context.Context, tx db.Transaction) error {
		return db.RequireCronGrant(ctx, tx, p.UID, g.ack.ExecutionActor, "observe")
	})
	// An enrolled mutation already carries reporter, enrollment and host fences.
	enrolledReport := reporting && g.reporter.kind == "enrollment"
	if !enrolledReport && g.reporter.actor != "" && g.reporter.actor != g.ack.ExecutionActor {
		ctx = runtimeGrantFence(ctx, cfg.DB.ProjectAccessTransactionFence(g.reporter.actor, []string{p.UID}))
	}
	if g.reporter.kind == "db_token" {
		token, err := cfg.DB.APITokenByID(ctx, g.reporter.id)
		if errors.Is(err, db.ErrNotFound) || err == nil && token.Actor != g.reporter.actor {
			return errRuntimeRevoked
		}
		if err != nil {
			return err
		}
		ctx = runtimeGrantFence(ctx, db.ActorTokenTransactionFence(token))
	}
	if g.reporter.kind == "enrollment" && !reporting {
		b, err := cfg.DB.FederationBindingByProject(ctx, p.ID)
		if errors.Is(err, db.ErrNotFound) || err == nil && (!b.Enabled || b.Role != db.FederationRoleHub) {
			return errRuntimeRevoked
		}
		if err != nil {
			return err
		}
		e, err := es.lookup(ctx, cfg.DB, p.ID, g.reporter.id)
		if errors.Is(err, db.ErrNotFound) || err == nil && runtimeEnrollment(e) != g.reporter {
			return errRuntimeRevoked
		}
		if err != nil {
			return err
		}
		ctx = runtimeGrantFence(ctx, cfg.DB.FederationEnrollmentTransactionFence(e, p.ID, "push"))
		if cfg.HostFederationAccess != nil {
			decision, err := cfg.HostFederationAccess.AuthorizeFederation(ctx, HostFederationAccessRequest{Enrollment: e, EnrollmentProjectUID: p.UID, Project: p, Capability: "push", Operation: federationTransportOperation("confirmCronRuntime")})
			if errors.Is(err, ErrHostAccessDenied) {
				return errRuntimeRevoked
			}
			if err != nil || decision.TransactionFence == nil {
				return runtimeDenied()
			}
			ctx = runtimeGrantFence(ctx, decision.TransactionFence)
		}
	}
	return cronForwardAdmission(ctx, cfg.DB, p.ID, p.UID)
}

func runtimeGrantRevoked(err error) bool {
	return errors.Is(err, errRuntimeRevoked) && !errors.Is(err, db.ErrTransactionFinalizationFailed)
}

// Caller holds mu. A slow authorization check must never invalidate a
// replacement or a more recent confirmation. Preserve the sequence fence.
func (r *cronEligibility) invalidate(key cronRuntimeKey, ack api.RuntimeAcknowledgement) {
	g := r.grants[key]
	if g.ack.Generation == ack.Generation && g.ack.Sequence == ack.Sequence {
		g.invalidations++
		g.ack.Active = false
		g.last = cron.RuntimeConfirmation{}
		r.grants[key] = g
	}
}

// Caller holds mu. An older pause snapshot cannot cancel a confirmation
// accepted against a later project revision after resume.
func (r *cronEligibility) invalidatePausedProject(p db.Project) {
	for key, g := range r.grants {
		if key.projectID == p.ID && g.ack.ProjectUID == p.UID && g.ack.Active && g.projectRevision <= p.Revision {
			r.invalidate(key, g.ack)
		}
	}
}

// Only a missing project or a reused ID frees capacity. Archive and
// confirmation expiry must retain the generation and sequence fences.
func (r *cronEligibility) prunePurged(ctx context.Context, store db.Storage, snapshot map[cronRuntimeKey]string) error {
	projects := map[int64]string{}
	for k := range snapshot {
		if _, checked := projects[k.projectID]; !checked {
			p, err := store.ProjectByID(ctx, k.projectID)
			if err != nil && !errors.Is(err, db.ErrNotFound) {
				return err
			}
			projects[k.projectID] = p.UID
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	for k, generation := range snapshot {
		ack := r.grants[k].ack
		if ack.Generation == generation && projects[k.projectID] != ack.ProjectUID {
			delete(r.grants, k)
		}
	}
	return nil
}

func (r *cronEligibility) change(ctx context.Context, cfg ServerConfig, p db.Project, id string, grant *api.RuntimeGrant) (*api.RuntimeGrantResponse, error) {
	key := cronRuntimeKey{p.ID, id}
	r.mu.Lock()
	previous, exists := r.grants[key]
	var snapshot map[cronRuntimeKey]string
	if grant != nil && !exists && len(r.grants) >= r.limit {
		snapshot = make(map[cronRuntimeKey]string, len(r.grants))
		for k, g := range r.grants {
			snapshot[k] = g.ack.Generation
		}
	}
	r.mu.Unlock()
	if grant == nil {
		if err := cronForwardAdmission(ctx, cfg.DB, p.ID, p.UID); err != nil {
			return nil, runtimeDenied()
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if previous.ack.ProjectUID != p.UID || r.grants[key].ack.Generation != previous.ack.Generation {
			return nil, api.NewError(404, "not_found", "runtime grant not found on this root", "Check the root daemon and runtime UID.", nil)
		}
		delete(r.grants, key)
		return nil, nil
	}
	if snapshot != nil {
		if err := r.prunePurged(ctx, cfg.DB, snapshot); err != nil {
			return nil, internalAPIError(err)
		}
	}
	var es runtimeEnrollments
	reporter, err := es.grantAuthority(ctx, cfg, p, *grant)
	if err != nil {
		return nil, err
	}
	generation, err := uid.New()
	if err != nil {
		return nil, internalAPIError(err)
	}
	info := api.RuntimeGrantInfo{Epoch: r.epoch, Generation: generation, RuntimeUID: id, ProjectUID: p.UID, Adapter: grant.Adapter, ExecutionActor: grant.ExecutionActor}
	g := runtimeGrant{reporter: reporter, ack: api.RuntimeAcknowledgement{RuntimeGrantInfo: info}}
	if err := es.checkRuntimeGrant(ctx, cfg, p, g, false); err != nil {
		return nil, runtimeDenied()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.grants[key].ack.Generation != previous.ack.Generation {
		return nil, eligibilityConflict("runtime grant changed")
	}
	if !exists && len(r.grants) >= r.limit {
		return nil, api.NewError(429, "cron_runtime_limit", "runtime grant capacity reached", "Revoke an unused grant.", nil)
	}
	r.grants[key] = g
	return &api.RuntimeGrantResponse{Body: info}, nil
}

func (g runtimeGrant) checkConfirmation(c cron.RuntimeConfirmation) error {
	if c.Epoch != g.ack.Epoch || c.Generation != g.ack.Generation || c.Adapter != g.ack.Adapter || c.Sequence < g.ack.Sequence {
		return eligibilityConflict("stale or mismatched confirmation")
	}
	if c.Sequence == g.ack.Sequence && (g.last.Sequence == 0 || c.Active != g.last.Active || c.IntervalSeconds != g.last.IntervalSeconds || !slices.Equal(c.Selections, g.last.Selections)) {
		return eligibilityConflict("sequence already used")
	}
	return nil
}

func (r *cronEligibility) report(ctx context.Context, cfg ServerConfig, p db.Project, id string, a runtimeAuthority, c *cron.RuntimeConfirmation) (api.RuntimeAcknowledgement, error) {
	key := cronRuntimeKey{p.ID, id}
	r.mu.Lock()
	g, ok := r.grants[key]
	if !ok || g.reporter != a {
		r.mu.Unlock()
		return api.RuntimeAcknowledgement{}, runtimeDenied()
	}
	if c != nil && db.CronProjectPauseFromMetadata(p.Metadata) != nil {
		r.invalidatePausedProject(p)
		g = r.grants[key]
	}
	r.mu.Unlock()
	if c != nil {
		if err := g.checkConfirmation(*c); err != nil {
			return api.RuntimeAcknowledgement{}, err
		}
		if c.Sequence > g.ack.Sequence {
			if err := checkRuntimeSelections(ctx, cfg, p, *c); err != nil {
				return api.RuntimeAcknowledgement{}, err
			}
		}
	}
	var es runtimeEnrollments
	err := es.checkRuntimeGrant(ctx, cfg, p, g, c != nil)
	r.mu.Lock()
	defer r.mu.Unlock()
	if err != nil {
		if runtimeGrantRevoked(err) {
			r.invalidate(key, g.ack)
		}
		return api.RuntimeAcknowledgement{}, runtimeDenied()
	}
	// Authorization and definition reads may overlap a replacement,
	// withdrawal, invalidation or an identical retry.
	latest := r.grants[key]
	if latest.ack.Generation != g.ack.Generation || latest.invalidations != g.invalidations {
		return api.RuntimeAcknowledgement{}, eligibilityConflict("runtime grant changed")
	}
	if latest.ack.Sequence != g.ack.Sequence {
		if c == nil || c.Sequence != latest.ack.Sequence {
			return api.RuntimeAcknowledgement{}, eligibilityConflict("confirmation changed")
		}
		if err := latest.checkConfirmation(*c); err != nil {
			return api.RuntimeAcknowledgement{}, err
		}
		return latest.ack, nil
	}
	if c == nil || c.Sequence == g.ack.Sequence {
		return g.ack, nil
	}
	now := r.clock().UTC()
	g.projectRevision = p.Revision
	g.last = *c
	g.last.Selections = slices.Clone(c.Selections)
	g.ack.Sequence = c.Sequence
	g.ack.Active = c.Active
	g.ack.ConfirmedAt = now
	g.ack.ExpiresAt = now
	if c.Active {
		g.ack.ExpiresAt = runtimeExpiry(now, c.IntervalSeconds)
	}
	if err := ctx.Err(); err != nil {
		return api.RuntimeAcknowledgement{}, err
	}
	r.grants[key] = g
	return g.ack, nil
}

func (r *cronEligibility) candidates(ctx context.Context, cfg ServerConfig, p db.Project, id string) (*api.CronCandidatesResponse, error) {
	out := api.CronCandidates{ProjectUID: p.UID, Coverage: "unknown", Candidates: []api.RuntimeAcknowledgement{}}
	policy, err := cronExecutionPolicy(ctx, cfg, p)
	if err != nil || policy.Replica {
		return nil, cronForwardUnavailable("root project binding unavailable")
	}
	if db.CronProjectPauseFromMetadata(p.Metadata) != nil {
		r.mu.Lock()
		r.invalidatePausedProject(p)
		r.mu.Unlock()
	}
	current, adapter, err := currentRuntimeSelection(ctx, cfg, p, policy, id)
	out.RuntimeSelection = current
	if errors.Is(err, db.ErrNotFound) {
		return &api.CronCandidatesResponse{Body: out}, nil
	}
	if err != nil {
		return nil, cronAPIError(ctx, cfg, err, p.ID, id, true)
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
	var es runtimeEnrollments
	for _, g := range matches {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := es.checkRuntimeGrant(ctx, cfg, p, g, false); err != nil {
			if !runtimeGrantRevoked(err) {
				return nil, cronForwardUnavailable("runtime authorization unavailable")
			}
			r.mu.Lock()
			r.invalidate(cronRuntimeKey{p.ID, g.ack.RuntimeUID}, g.ack)
			r.mu.Unlock()
		} else {
			out.Candidates = append(out.Candidates, g.ack)
		}
	}
	r.mu.Lock()
	now = r.clock()
	out.Candidates = slices.DeleteFunc(out.Candidates, func(a api.RuntimeAcknowledgement) bool {
		latest := r.grants[cronRuntimeKey{p.ID, a.RuntimeUID}].ack
		return !latest.Active || latest.Generation != a.Generation || latest.Sequence != a.Sequence || !now.Before(a.ExpiresAt)
	})
	r.mu.Unlock()
	slices.SortFunc(out.Candidates, func(a, b api.RuntimeAcknowledgement) int { return cmp.Compare(a.RuntimeUID, b.RuntimeUID) })
	return &api.CronCandidatesResponse{Body: out}, nil
}
