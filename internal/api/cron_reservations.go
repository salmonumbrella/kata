package api

import "go.kenn.io/kata/internal/db"

type CronReservationPath struct {
	Authorization string `header:"Authorization"`
	ProjectID     int64  `path:"project_id"`
	UID           string `path:"cron_uid"`
}
type CronReservationBody struct {
	Actor         string `json:"actor,omitempty"`
	OccurrenceKey string `json:"occurrence_key"`
	RunUID        string `json:"run_uid"`
}
type ReserveCronOccurrenceRequest struct {
	CronReservationPath
	Body CronReservationBody
}
type GetCronReservationRequest struct {
	CronReservationPath
	OccurrenceKey string `query:"occurrence_key" required:"true"`
}
type CronReservationResponse struct{ Body db.CronReservationResult }
