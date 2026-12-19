package daemon

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
)

func registerCronOccurrenceHandler(h huma.API, cfg ServerConfig, path string) {
	huma.Register(h, huma.Operation{
		OperationID: "getCronJobOccurrences", Method: http.MethodGet, Path: path + "/{cron_uid}/occurrences",
		Summary: "Compare an adapter job's scheduled times with retained reports",
	}, func(ctx context.Context, in *api.CronOccurrencesRequest) (*api.CronOccurrencesResponse, error) {
		if _, err := activeProjectByID(ctx, cfg.DB, in.ProjectID); err != nil {
			return nil, err
		}
		_, inputs, err := readCronOccurrences(ctx, cfg, in.ProjectID, []string{in.UID}, in.Since, in.Until, daemonObservationTime(cfg))
		if err != nil {
			return nil, err
		}
		if len(inputs) == 0 {
			return nil, cronAPIError(ctx, cfg, db.ErrNotFound, in.ProjectID, in.UID, true)
		}
		report, err := cron.CompareOccurrences(inputs[0])
		if err != nil {
			return nil, cronAPIError(ctx, cfg, err, in.ProjectID, in.UID, true)
		}
		return &api.CronOccurrencesResponse{Body: report}, nil
	})
}

func readCronOccurrences(ctx context.Context, cfg ServerConfig, projectID int64, ids []string, since, until string, now time.Time) (cron.OccurrenceWindow, []cron.OccurrenceInput, error) {
	window, err := cron.ParseOccurrenceWindow(since, until)
	if err != nil {
		return window, nil, cronAPIError(ctx, cfg, err, projectID, "", true)
	}
	window.AsOf = now.UTC()
	inputs, err := cfg.DB.ReadOccurrenceEvidence(ctx, db.OccurrenceQuery{
		OccurrenceWindow: window, ProjectID: projectID, JobUIDs: ids,
	})
	if err != nil {
		return window, nil, cronAPIError(ctx, cfg, err, projectID, "", true)
	}
	return window, inputs, nil
}

func cronJobAttention(ctx context.Context, cfg ServerConfig, in *api.ListCronJobsRequest, now time.Time) (*api.CronJobAttention, error) {
	window, inputs, err := readCronOccurrences(ctx, cfg, in.ProjectID, nil, in.Since, in.Until, now)
	if err != nil {
		return nil, err
	}
	out := &api.CronJobAttention{
		OccurrenceWindow: window, ProjectID: in.ProjectID, TotalJobs: len(inputs), Jobs: []api.CronAttentionJob{},
	}
	for _, input := range inputs {
		report, err := cron.CompareOccurrences(input)
		if err != nil {
			return nil, cronAPIError(ctx, cfg, err, in.ProjectID, input.JobUID, true)
		}
		switch report.Coverage {
		case "unsupported":
			out.UnsupportedJobs++
		case "complete":
			row := api.CronAttentionJob{JobUID: input.JobUID, Name: input.JobName}
			for _, slot := range report.Slots {
				if slot.State == "unreported" {
					if row.UnreportedCount == 0 {
						row.FirstUnreportedAt = slot.ScheduledAt
					}
					row.UnreportedCount++
				}
			}
			if row.UnreportedCount > 0 {
				row.OccurrencesCommand = fmt.Sprintf("kata cron job occurrences %s --since %s --until %s --project %d",
					row.JobUID, window.Since.Format(time.RFC3339Nano), window.Until.Format(time.RFC3339Nano), in.ProjectID)
				out.Jobs = append(out.Jobs, row)
			}
		default:
			out.IncompleteJobs++
		}
	}
	return out, nil
}
