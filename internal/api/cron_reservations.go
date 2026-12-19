package api

import "go.kenn.io/kata/internal/db"

// CronReservationsFeature advertises root arbitration and grant recovery.
const CronReservationsFeature = "cron_reservations_v1"

// CronReservationRequest identifies a project and the saved attempt.
type CronReservationRequest struct {
	CronProjectRequest
	Authorization string `header:"Authorization"`
	RunUID        string `path:"run_uid"`
	// Forwarding binds the numeric route to the portable project.
	ProjectUID string `query:"project_uid"`
}

// CronReservationBody binds an attempt to one job occurrence.
type CronReservationBody struct {
	JobUID             string `json:"job_uid"`
	DefinitionEventUID string `json:"definition_event_uid"`
	OccurrenceKey      string `json:"occurrence_key"`
	Actor              string `json:"actor,omitempty"`
	ExecutorLabel      string `json:"executor_label,omitempty"`
	CompareOnly        bool   `json:"compare_only,omitempty"`
	OriginActor        string `json:"origin_actor,omitempty"`
}

// ReserveCronOccurrenceRequest requests a grant or replays an attempt.
type ReserveCronOccurrenceRequest struct {
	CronReservationRequest
	Body CronReservationBody
}

// CronReservationResponseBody identifies the responding root and its decision.
type CronReservationResponseBody struct {
	ProjectUID           string              `json:"project_uid"`
	RunUID               string              `json:"run_uid"`
	AuthorityInstanceUID string              `json:"authority_instance_uid"`
	Status               string              `json:"status" enum:"granted,absent"`
	Grant                *db.CronReservation `json:"grant,omitempty"`
	Replayed             bool                `json:"replayed"`
}

// CronReservationResponse wraps the authoritative grant or lookup result.
type CronReservationResponse struct{ Body CronReservationResponseBody }
