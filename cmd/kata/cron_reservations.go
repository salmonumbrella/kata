package main

import (
	"context"
	"strings"

	"github.com/spf13/cobra"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

const apiVersionCronReservations = "0.147.0"

func newCronReserveCmd() *cobra.Command {
	var job, event, key, executor string
	command := &cobra.Command{
		Use: "reserve <run-uid>", Short: "reserve a job occurrence at its root before launch", Args: cobra.ExactArgs(1),
		Long: `Persist the unique run UID and request before sending it. Retry unchanged
after a timeout. Check local launch history and current policy before submitting
the running observation. A reservation alone never authorizes launch.`,
		Example: `  kata cron run reserve <run-uid> --job-uid <job-uid> --definition-event-uid <event-uid> --occurrence-key 2030-01-02T03:04:05Z --json
  kata cron run reserve show <run-uid> --json`,
	}
	execute := func(cmd *cobra.Command, id string, show bool) error {
		run, err := normalizedCronCLIUID(id)
		if err != nil {
			return cronCLIValidation("run-uid must be a 26-character ULID")
		}
		if !show {
			job, err = normalizedCronCLIUID(job)
			if err != nil {
				return cronCLIValidation("--job-uid must be a 26-character ULID")
			}
			event, err = normalizedCronCLIUID(event)
			if err != nil {
				return cronCLIValidation("--definition-event-uid must be a 26-character ULID")
			}
			if executor != "" && (strings.TrimSpace(executor) == "" || len(executor) > 256) {
				return cronCLIValidation("--executor-label must be nonblank and at most 256 bytes")
			}
			if strings.TrimSpace(key) == "" {
				return cronCLIValidation("--occurrence-key is required")
			}
		}
		return runCronControl(cmd, false, !show, cronControlOptions{version: apiVersionCronReservations, feature: "cron reservations", forwarded: true}, func(ctx context.Context, c *kataclient.Client, pid int64, actor string) ([]byte, error) {
			if show {
				response, err := c.ShowCronReservationWithResponse(ctx, &generated.ShowCronReservationRequestOptions{PathParams: &generated.ShowCronReservationPath{ProjectID: pid, RunUID: run}})
				if response == nil {
					return nil, externalCLITransportError(response, err)
				}
				return cronCLIResponse(response.StatusCode, response.Body, err)
			}
			body := generated.CronReservationBody{JobUID: job, DefinitionEventUID: event, OccurrenceKey: key, Actor: &actor}
			if executor != "" {
				body.ExecutorLabel = &executor
			}
			response, err := c.ReserveCronOccurrenceWithResponse(ctx, &generated.ReserveCronOccurrenceRequestOptions{PathParams: &generated.ReserveCronOccurrencePath{ProjectID: pid, RunUID: run}, Body: &body})
			if response == nil {
				return nil, externalCLITransportError(response, err)
			}
			return cronCLIResponse(response.StatusCode, response.Body, err)
		})
	}
	command.RunE = func(cmd *cobra.Command, args []string) error { return execute(cmd, args[0], false) }
	command.Flags().StringVar(&job, "job-uid", "", "job ULID (required)")
	command.Flags().StringVar(&event, "definition-event-uid", "", "job definition event ULID (required)")
	command.Flags().StringVar(&key, "occurrence-key", "", "scheduled RFC3339 instant or request:<UID> (required)")
	command.Flags().StringVar(&executor, "executor-label", "", "stable executor label (up to 256 bytes)")
	command.AddCommand(&cobra.Command{Use: "show <run-uid>", Short: "look up a retained grant after an uncertain response", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error { return execute(cmd, args[0], true) }})
	return command
}
