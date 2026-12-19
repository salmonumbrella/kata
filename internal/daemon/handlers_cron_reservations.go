package daemon

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/uid"
)

func registerCronReservationHandlers(h huma.API, cfg ServerConfig) {
	const path = "/api/v1/projects/{project_id}/cron/reservations/{run_uid}"
	huma.Register(h, huma.Operation{OperationID: "reserveCronOccurrence", Method: http.MethodPut, Path: path, MaxBodyBytes: 8192, Errors: []int{400, 401, 403, 404, 409, 503}}, func(ctx context.Context, in *api.ReserveCronOccurrenceRequest) (*api.CronReservationResponse, error) {
		ctx, principal, err := resolveCapabilityPrincipal(ctx, cfg, in.ProjectID, in.Authorization, api.ClaimActionBody{Holder: in.Body.Actor}, federationTransportOperation("reserveCronOccurrence"), true, "push", false)
		if err != nil {
			return nil, err
		}
		b := &in.Body
		if principal.Enrollment {
			fed := principal.Federation
			if fed.ScopedProjectID != in.ProjectID || fed.Actor == "" || (b.Actor != "" && b.Actor != fed.Actor) {
				return nil, federationCredentialDenied()
			}
			if b.OriginActor != "" && (!fed.RelayServeDownstream || fed.RelayProtocolVersion != db.RelayProtocolVersion || fed.RelayBindingUID == "") {
				return nil, federationCredentialDenied()
			}
			ctx = context.WithValue(ctx, cronAccessContextKey{}, db.CronAccessCheck{Actor: fed.Actor, Enforce: true})
			b.Actor = fed.Actor
		} else {
			if b.OriginActor != "" {
				return nil, federationCredentialDenied()
			}
			if principal.OwnerAuthority {
				ctx = context.WithValue(ctx, cronAccessContextKey{}, db.CronAccessCheck{})
			}
			b.Actor = principal.Holder
			if principal.AuthenticatedHost {
				// A host's claim holder is a subject hash, not its actor.
				b.Actor = actorFor(ctx, "")
			}
			if err := validateActor(b.Actor); err != nil {
				return nil, err
			}
			ctx = withCronTokenFence(ctx)
		}
		return routeCronReservation(ctx, cfg, in.CronReservationRequest, b, principal.Enrollment)
	})
	huma.Register(h, huma.Operation{OperationID: "showCronReservation", Method: http.MethodGet, Path: path, Errors: []int{400, 401, 403, 404, 503}}, func(ctx context.Context, in *api.CronReservationRequest) (*api.CronReservationResponse, error) {
		ctx, principal, err := authorizeCapabilityRead(ctx, cfg, in.ProjectID, in.Authorization, "pull", "showCronReservation")
		if err != nil {
			return nil, err
		}
		if principal.Enrollment {
			ctx = context.WithValue(ctx, cronAccessContextKey{}, db.CronAccessCheck{Actor: principal.Federation.Actor, Enforce: true})
		} else if principal.OwnerAuthority {
			ctx = context.WithValue(ctx, cronAccessContextKey{}, db.CronAccessCheck{})
		}
		return routeCronReservation(ctx, cfg, *in, nil, principal.Enrollment)
	})
}

func reservationPending() error {
	return api.NewError(503, "cron_reservation_pending", db.ErrCronReservationPending.Error(), "Keep pending. Look up the saved run UID or retry unchanged before launching.", nil)
}

func routeCronReservation(ctx context.Context, cfg ServerConfig, in api.CronReservationRequest, body *api.CronReservationBody, enrolled bool) (*api.CronReservationResponse, error) {
	if !uid.Valid(in.RunUID) || strings.ToUpper(in.RunUID) != in.RunUID {
		return nil, api.NewError(400, "validation", "invalid run UID", "", nil)
	}
	project, err := activeProjectByID(ctx, cfg.DB, in.ProjectID)
	if err != nil {
		return nil, err
	}
	if (enrolled || in.ProjectUID != "") && in.ProjectUID != project.UID {
		return nil, reservationPending()
	}
	binding, err := cfg.DB.FederationBindingByProject(ctx, project.ID)
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		return nil, reservationPending()
	}
	if err == nil {
		if !binding.Enabled {
			return nil, reservationPending()
		}
		if binding.Role == db.FederationRoleSpoke {
			if body != nil {
				if err := db.ValidateCronReservationInput(body.JobUID, body.DefinitionEventUID, body.ExecutorLabel); err != nil {
					return nil, cronAPIError(ctx, cfg, err, in.ProjectID, "", true)
				}
				body.OccurrenceKey, _, err = db.CanonicalCronOccurrence(body.OccurrenceKey)
				if err != nil {
					return nil, cronAPIError(ctx, cfg, err, in.ProjectID, "", true)
				}
			}
			return forwardReservation(ctx, cfg, project, binding, in.RunUID, body, enrolled)
		}
		if binding.Role != db.FederationRoleHub {
			return nil, reservationPending()
		}
	} else if enrolled {
		return nil, reservationPending()
	}
	opts := db.CronReservationOptions{Access: cronRequestAccess(ctx), LegacyOwner: cfg.CronExecution.ReservationOwner(project.UID, cfg.DB.InstanceUID())}
	out := &api.CronReservationResponse{Body: api.CronReservationResponseBody{ProjectUID: project.UID, RunUID: in.RunUID, AuthorityInstanceUID: cfg.DB.InstanceUID(), Status: "granted"}}
	if body == nil {
		var grant db.CronReservation
		grant, err = cfg.DB.CronReservation(ctx, project.ID, project.UID, in.RunUID, opts)
		if err == nil {
			out.Body.Grant = &grant
			return out, nil
		}
		if errors.Is(err, db.ErrCronReservationAbsent) {
			out.Body.Status = "absent"
			return out, nil
		}
	} else {
		opts.CompareOnly = body.CompareOnly
		var result db.CronReservationResult
		result, err = cfg.DB.ReserveCronOccurrence(ctx, project.ID, reservationAttempt(project.UID, in.RunUID, body), opts)
		switch {
		case err == nil:
			if event := result.Event; event != nil {
				cfg.Publish().Event(event.ProjectID, *event)
			}
			out.Body.Grant = &result.Grant
			out.Body.Replayed = result.Replayed
			return out, nil
		case errors.Is(err, db.ErrCronOccurrenceReserved):
			return nil, api.NewError(409, "cron_occurrence_reserved", err.Error(), "Skip this occurrence.", map[string]any{"winner": result.Grant})
		case errors.Is(err, db.ErrCronReservationIdentity):
			return nil, api.NewError(409, "cron_reservation_identity_conflict", err.Error(), "Reuse the original request unchanged.", nil)
		case errors.Is(err, db.ErrCronReservationStale):
			return nil, api.NewError(409, "cron_reservation_stale_definition", err.Error(), "Refresh the job and reassess this occurrence before making a new attempt.", nil)
		case errors.Is(err, db.ErrCronOccurrenceDiscarded):
			return nil, api.NewError(409, "cron_occurrence_discarded", err.Error(), "Skip this discarded occurrence.", nil)
		case errors.Is(err, db.ErrCronCompareOnly):
			return nil, api.NewError(403, "cron_execution_not_enabled", err.Error(), "Check execution policy and refresh the job before retrying.", nil)
		}
	}
	if errors.Is(err, db.ErrCronReservationPending) {
		return nil, reservationPending()
	}
	return nil, cronAPIError(ctx, cfg, err, project.ID, "", true)
}

func reservationAttempt(project, run string, b *api.CronReservationBody) db.CronReservation {
	actor := b.Actor
	if b.OriginActor != "" {
		actor = b.OriginActor
	}
	return db.CronReservation{ProjectUID: project, JobUID: b.JobUID, RunUID: run, DefinitionEventUID: b.DefinitionEventUID, OccurrenceKey: b.OccurrenceKey, Actor: actor, ExecutorLabel: b.ExecutorLabel}
}

func forwardReservation(ctx context.Context, cfg ServerConfig, p db.Project, b db.FederationBinding, run string, body *api.CronReservationBody, enrolled bool) (*api.CronReservationResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if b.HubProjectUID != p.UID || (body != nil && !b.PushEnabled) || (enrolled && (b.RelayConfig == nil || !b.RelayConfig.ServeDownstream)) {
		return nil, reservationPending()
	}
	if r := b.RelayConfig; r != nil && (r.UpstreamRevoked || r.Validate(cfg.DB.InstanceUID()) != nil) {
		return nil, reservationPending()
	}
	finish, err := beginDocbankForward(ctx, cfg, b)
	if err != nil {
		return nil, reservationPending()
	}
	defer finish()
	client, cred, origin, err := resolveCronHubTransport(ctx, cfg, p.UID, b)
	if err != nil || cred.Signing == nil || cred.Actor != b.Actor {
		return nil, reservationPending()
	}
	method := http.MethodGet
	var payload any
	if body != nil {
		method = http.MethodPut
		if enrolled {
			if body.OriginActor == "" {
				body.OriginActor = body.Actor
			}
		} else {
			policy := replicaCronPolicy(cfg.CronExecution, p.Name, b.Actor)
			// Existing observations can finish after opt-out. They never authorize
			// a new reservation. A denied caller can still recover a committed grant.
			check := api.ObserveCronRunBody{JobUID: &body.JobUID, DefinitionEventUID: &body.DefinitionEventUID}
			if err := checkCronExecutionPolicy(ctx, cfg, p, policy, check, ""); err != nil {
				if e, ok := errors.AsType[*api.APIError](err); !ok || e.Status != 403 {
					return nil, reservationPending()
				}
				body.CompareOnly = true
			}
		}
		body.Actor = cred.Actor
		payload = body
	}
	if err := cfg.DB.AdmitCronReservationForward(ctx, p.ID, p.UID, cronRequestAccess(ctx)); err != nil {
		if errors.Is(err, db.ErrCronReservationPending) {
			return nil, reservationPending()
		}
		return nil, cronAPIError(ctx, cfg, err, p.ID, "", true)
	}
	current := func() bool {
		now, err := cfg.DB.FederationBindingByProject(ctx, p.ID)
		if err != nil || !sameDocbankForwardRoute(b, now) || b.Actor != now.Actor || !reflect.DeepEqual(b.RelayConfig, now.RelayConfig) {
			return false
		}
		project, err := activeProjectByID(ctx, cfg.DB, p.ID)
		return err == nil && project.UID == p.UID
	}
	if !current() {
		return nil, reservationPending()
	}
	path := fmt.Sprintf("%s/api/v1/projects/%d/cron/reservations/%s?project_uid=%s", origin, b.HubProjectID, run, p.UID)
	out := &api.CronReservationResponse{}
	// A missing replay flag must never look like a fresh grant.
	var wire struct {
		api.CronReservationResponseBody
		Replayed *bool `json:"replayed"`
	}
	err = cronHubRequest(ctx, client, method, path, payload, &wire, p.ID)
	if !current() {
		return nil, reservationPending()
	}
	validRoot := func(authority string) bool {
		if !uid.Valid(authority) || authority == cfg.DB.InstanceUID() || b.RelayConfig != nil && authority != b.RelayConfig.AuthorityUID {
			return false
		}
		pin, err := cfg.DB.RootAuthority(ctx, p.UID)
		return errors.Is(err, db.ErrNotFound) || err == nil && pin.AuthorityUID == authority
	}
	if err != nil {
		e, ok := errors.AsType[*api.APIError](err)
		if !ok {
			return nil, reservationPending()
		}
		switch {
		case body != nil && e.Status == 409 && e.Code == "cron_occurrence_reserved":
			raw, _ := e.Data["winner"].(jsontext.Value)
			var winner db.CronReservation
			if json.Unmarshal(raw, &winner) != nil || db.ValidateCronReservation(winner) != nil || !validRoot(winner.AuthorityInstanceUID) || winner.ProjectUID != p.UID || winner.JobUID != body.JobUID || winner.OccurrenceKey != body.OccurrenceKey || winner.RunUID == run {
				return nil, reservationPending()
			}
			return nil, e
		case body != nil && e.Status == 409 && (e.Code == "cron_reservation_identity_conflict" || e.Code == "cron_reservation_stale_definition" || e.Code == "cron_occurrence_discarded"), e.Status == 403 && (e.Code == "cron_execution_not_enabled" || e.Code == "cron_permission_denied"), e.Status == 400 && e.Code == "validation":
			return nil, e
		default:
			return nil, reservationPending()
		}
	}
	if wire.Replayed == nil || body == nil && *wire.Replayed {
		return nil, reservationPending()
	}
	out.Body = wire.CronReservationResponseBody
	out.Body.Replayed = *wire.Replayed
	result := out.Body
	if result.ProjectUID != p.UID || result.RunUID != run || !validRoot(result.AuthorityInstanceUID) {
		return nil, reservationPending()
	}
	if body == nil && result.Status == "absent" && result.Grant == nil {
		return out, nil
	}
	grant := result.Grant
	if result.Status != "granted" || grant == nil || db.ValidateCronReservation(*grant) != nil || grant.ProjectUID != p.UID || grant.RunUID != run || grant.AuthorityInstanceUID != result.AuthorityInstanceUID {
		return nil, reservationPending()
	}
	if body != nil {
		expected := reservationAttempt(p.UID, run, body)
		expected.CreatedAt, expected.AuthorityInstanceUID = grant.CreatedAt, grant.AuthorityInstanceUID
		if expected != *grant || body.CompareOnly && !result.Replayed {
			return nil, reservationPending()
		}
	}
	return out, nil
}
