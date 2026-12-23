package api

import "go.kenn.io/kata/internal/db"

// CronReservationPath addresses one job's reservations. Authorization may carry
// a federation enrollment token.
type CronReservationPath struct {
	Authorization string `header:"Authorization"`
	ProjectID     int64  `path:"project_id"`
	UID           string `path:"cron_uid"`
}

// CronReservationBody names the occurrence to reserve and the run claiming it.
// Retry with the same RunUID to replay a grant.
type CronReservationBody struct {
	Actor         string `json:"actor,omitempty"`
	OccurrenceKey string `json:"occurrence_key"`
	RunUID        string `json:"run_uid"`
}

// ReserveCronOccurrenceRequest asks to reserve one occurrence for one run.
type ReserveCronOccurrenceRequest struct {
	CronReservationPath
	Body CronReservationBody
}

// GetCronReservationRequest looks up one occurrence's reservation without claiming it.
type GetCronReservationRequest struct {
	CronReservationPath
	OccurrenceKey string `query:"occurrence_key" required:"true"`
}

// CronReservationResponse carries the granted or existing reservation. A reserve
// request that lost to another run gets a 409 error instead.
type CronReservationResponse struct{ Body db.CronReservationResult }
