package api

import (
	"net/url"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/kata/internal/cron"
)

// CronOccurrencesAPIVersion is the first daemon API with scheduled run evidence.
const CronOccurrencesAPIVersion = "0.147.0"

// CronAttentionAPIVersion is the first job list with project evidence.
const CronAttentionAPIVersion = "0.148.0"

// CronOccurrencesRequest selects scheduled instants, independently of when
// their observations arrived.
type CronOccurrencesRequest struct {
	CronDefinitionRequest
	Since string `query:"since" required:"true" doc:"Inclusive RFC 3339 schedule time"`
	Until string `query:"until" required:"true" doc:"Exclusive RFC 3339 schedule time, at most 24 hours after since and no later than the server clock"`
}

// Resolve rejects malformed query encoding and ambiguous time bounds.
func (in *CronOccurrencesRequest) Resolve(ctx huma.Context) []error {
	q, err := cronQueryValues(ctx)
	if err != nil {
		return []error{err}
	}
	return occurrenceBounds(q)
}

func occurrenceBounds(q url.Values) []error {
	if len(q["since"]) != 1 || len(q["until"]) != 1 {
		return []error{NewError(400, "validation", "supply since and until exactly once", "", nil)}
	}
	return nil
}

// CronOccurrencesResponse contains only timing and attribution evidence.
type CronOccurrencesResponse struct{ Body cron.OccurrenceReport }

// CronJobAttention includes coverage counts even when no gaps are confirmed.
type CronJobAttention struct {
	cron.OccurrenceWindow
	ProjectID       int64              `json:"project_id"`
	TotalJobs       int                `json:"total_jobs"`
	IncompleteJobs  int                `json:"incomplete_jobs"`
	UnsupportedJobs int                `json:"unsupported_jobs"`
	Jobs            []CronAttentionJob `json:"jobs" doc:"Jobs with complete coverage and at least one scheduled time past grace without a retained report"`
}

// CronAttentionJob links a count to the exact single-job comparison.
type CronAttentionJob struct {
	JobUID             string    `json:"job_uid"`
	Name               string    `json:"name"`
	UnreportedCount    int       `json:"unreported_count"`
	FirstUnreportedAt  time.Time `json:"first_unreported_at"`
	OccurrencesCommand string    `json:"occurrences_command"`
}
