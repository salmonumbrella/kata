package daemon

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
)

func registerCronReservationHandlers(h huma.API, cfg ServerConfig) {
	const path = "/api/v1/projects/{project_id}/cron/jobs/{cron_uid}/reservation"
	huma.Register(h, huma.Operation{OperationID: "reserveCronOccurrence", Method: http.MethodPut, Path: path}, func(ctx context.Context, in *api.ReserveCronOccurrenceRequest) (*api.CronReservationResponse, error) {
		return handleCronReservation(ctx, cfg, in.CronReservationPath, in.Body, true)
	})
	huma.Register(h, huma.Operation{OperationID: "getCronReservation", Method: http.MethodGet, Path: path}, func(ctx context.Context, in *api.GetCronReservationRequest) (*api.CronReservationResponse, error) {
		return handleCronReservation(ctx, cfg, in.CronReservationPath, api.CronReservationBody{OccurrenceKey: in.OccurrenceKey}, false)
	})
}

func reservationPending() error {
	return api.NewError(503, "cron_reservation_pending", "reservation outcome unavailable", "Do not launch. The project may lack authority to grant new reservations.", nil)
}

func handleCronReservation(ctx context.Context, cfg ServerConfig, path api.CronReservationPath, body api.CronReservationBody, write bool) (*api.CronReservationResponse, error) {
	op := "getCronReservation"
	if write {
		op = "reserveCronOccurrence"
	}
	id := path.ProjectID
	ctx, actor, enrolled, err := cronJobWriteContext(ctx, cfg, id, path.Authorization, body.Actor, op)
	if err != nil {
		return nil, err
	}
	p := db.CronReservationParams{ProjectID: id, JobUID: path.UID, Actor: actor, RunUID: body.RunUID, OccurrenceKey: body.OccurrenceKey, Access: cronRequestAccess(ctx)}
	project, err := activeProjectByID(ctx, cfg.DB, id)
	if err != nil {
		return nil, err
	}
	binding, err := cfg.DB.FederationBindingByProject(ctx, id)
	if err == nil && binding.Role != db.FederationRoleHub {
		if err = admitCronForward(ctx, cfg, project, &p, write); err != nil {
			return nil, cronAPIError(ctx, cfg, err, id, path.UID, true)
		}
		if write && !enrolled {
			policy, e := cronExecutionPolicy(ctx, cfg, project)
			if e != nil {
				return nil, reservationPending()
			}
			if policy.Replica && policy.Mode != string(config.ModeAll) {
				var ref api.ObserveCronRunRequest
				ref.Body.JobUID = &p.JobUID
				if e = checkCronExecutionDefinitions(ctx, cfg, project, policy, &ref, true); e != nil {
					return nil, cronAPIError(ctx, cfg, e, id, path.UID, true)
				}
			}
		}
		return forwardCronReservation(ctx, cfg, project, binding, p, write)
	}
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		return nil, reservationPending()
	}
	var result db.CronReservationResult
	if write {
		result, err = cfg.DB.ReserveCronOccurrence(ctx, p)
	} else {
		result, err = cfg.DB.CronReservation(ctx, p)
	}
	switch {
	case errors.Is(err, db.ErrCronReservationAbsent):
		return nil, api.NewError(404, "cron_reservation_absent", "no reservation", "", reservationData(result))
	case errors.Is(err, db.ErrCronReservationPending), errors.Is(err, db.ErrFederatedReadOnly):
		return nil, reservationPending()
	case err != nil:
		return nil, cronAPIError(ctx, cfg, err, id, path.UID, true)
	case result.Conflict:
		data := reservationData(result)
		data["winner"] = result.Winner
		return nil, api.NewError(409, "cron_occurrence_reserved", "occurrence reserved by run "+result.Winner.RunUID, "Do not launch.", data)
	}
	if result.Event != nil {
		cfg.Publish().Events(id, []db.Event{*result.Event})
	}
	return &api.CronReservationResponse{Body: result}, nil
}

// admitCronForward checks what a spoke or relay owes before forwarding. The
// root only sees the enrollment actor, so the local caller's grant is checked here.
func admitCronForward(ctx context.Context, cfg ServerConfig, project db.Project, p *db.CronReservationParams, write bool) error {
	if err := p.Normalize(write); err != nil || !p.Access.Enforce {
		return err
	}
	access, err := cfg.DB.CronActorAccess(ctx, project.UID, p.Access.Actor)
	if err != nil {
		return reservationPending()
	}
	if !access.Observe {
		return &db.CronPermissionError{Grant: "observe"}
	}
	return nil
}

func reservationData(r db.CronReservationResult) map[string]any {
	return map[string]any{"job_uid": r.JobUID, "occurrence_key": r.OccurrenceKey}
}

func forwardCronReservation(ctx context.Context, cfg ServerConfig, project db.Project, b db.FederationBinding, p db.CronReservationParams, write bool) (*api.CronReservationResponse, error) {
	if !b.Enabled || !b.PushEnabled || b.HubProjectUID != project.UID {
		return nil, reservationPending()
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	release, err := beginDocbankForward(ctx, cfg, b)
	if err != nil {
		return nil, reservationPending()
	}
	defer release()
	client, cred, origin, err := resolveCronHubTransport(ctx, cfg, project.UID, b)
	if err != nil {
		return nil, reservationPending()
	}
	if err = cronForwardAdmission(ctx, cfg.DB, project.ID, project.UID); err != nil {
		return nil, reservationPending()
	}
	endpoint := fmt.Sprintf("%s/api/v1/projects/%d/cron/jobs/%s/reservation", origin, b.HubProjectID, p.JobUID)
	method := http.MethodGet
	var body any
	if write {
		method = http.MethodPut
		body = api.CronReservationBody{Actor: cred.Actor, RunUID: p.RunUID, OccurrenceKey: p.OccurrenceKey}
	} else {
		endpoint += "?occurrence_key=" + url.QueryEscape(p.OccurrenceKey)
	}
	var out api.CronReservationResponse
	err = cronHubRequest(ctx, client, method, endpoint, body, &out.Body, project.ID)
	if err != nil {
		return reservationForwardError(err, p, write)
	}
	r := out.Body
	if r.JobUID != p.JobUID || r.OccurrenceKey != p.OccurrenceKey || !r.Winner.Valid() || write && r.Winner.RunUID != p.RunUID {
		return nil, reservationPending()
	}
	return &out, nil
}

func reservationForwardError(err error, p db.CronReservationParams, write bool) (*api.CronReservationResponse, error) {
	e, ok := errors.AsType[*api.APIError](err)
	if !ok {
		return nil, reservationPending()
	}
	if e.Status == 400 || e.Status == 403 {
		return nil, e
	}
	decode := func(key string, dst any) bool {
		raw, ok := e.Data[key].(jsontext.Value)
		return ok && json.Unmarshal(raw, dst) == nil
	}
	var job, key string
	if !decode("job_uid", &job) || job != p.JobUID || !decode("occurrence_key", &key) || key != p.OccurrenceKey {
		return nil, reservationPending()
	}
	if !write && e.Status == 404 && e.Code == "cron_reservation_absent" {
		return nil, e
	}
	var winner db.CronWinner
	if write && e.Status == 409 && e.Code == "cron_occurrence_reserved" && decode("winner", &winner) && winner.Valid() && winner.RunUID != p.RunUID {
		return nil, e
	}
	return nil, reservationPending()
}
