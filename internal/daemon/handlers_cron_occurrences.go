package daemon

import (
	"context"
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
		inputs, err := readCronOccurrences(ctx, cfg, in.ProjectID, []string{in.UID}, in.Since, in.Until, daemonObservationTime(cfg))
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

func readCronOccurrences(ctx context.Context, cfg ServerConfig, projectID int64, ids []string, since, until string, now time.Time) ([]cron.OccurrenceInput, error) {
	window, err := cron.ParseOccurrenceWindow(since, until)
	if err != nil {
		return nil, cronAPIError(ctx, cfg, err, projectID, "", true)
	}
	window.AsOf = now
	inputs, err := cfg.DB.ReadOccurrenceEvidence(ctx, db.OccurrenceQuery{
		OccurrenceWindow: window, ProjectID: projectID, JobUIDs: ids,
	})
	if err != nil {
		return nil, cronAPIError(ctx, cfg, err, projectID, "", true)
	}
	return inputs, nil
}
