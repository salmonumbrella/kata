package main

import (
	"context"

	"github.com/spf13/cobra"
	"go.kenn.io/kata/internal/cron"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

func newCronReservationCmd(write bool) *cobra.Command {
	name, short := "reservation", "look up the run that reserved an occurrence"
	if write {
		name, short = "reserve", "reserve an occurrence before launching a run"
	}
	var key, run string
	cmd := &cobra.Command{Use: name + " <job-uid>", Short: short, Args: cobra.ExactArgs(1)}
	cmd.Flags().StringVar(&key, "occurrence-key", "", "shared RFC3339 due instant or request:<uid>")
	_ = cmd.MarkFlagRequired("occurrence-key")
	if write {
		cmd.Flags().StringVar(&run, "run-uid", "", "fresh run UID saved before the first attempt and reused on retry")
		_ = cmd.MarkFlagRequired("run-uid")
	}
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		job, err := normalizedCronCLIUID(args[0])
		if err != nil {
			return err
		}
		if write {
			run, err = normalizedCronCLIUID(run)
			if err != nil {
				return err
			}
		}
		return runCronProjectCommand(cmd, cron.APIVersionReservations, false, write, func(ctx context.Context, c *kataclient.Client, id int64, actor string) ([]byte, error) {
			if write {
				wire, err := c.ReserveCronOccurrenceWithResponse(ctx, &generated.ReserveCronOccurrenceRequestOptions{PathParams: &generated.ReserveCronOccurrencePath{ProjectID: id, CronUID: job}, Body: &generated.CronReservationBody{Actor: &actor, OccurrenceKey: key, RunUID: run}})
				if wire == nil {
					return nil, externalCLITransportError(wire, err)
				}
				return cronCLIResponse(wire.StatusCode, wire.Body, err)
			}
			wire, err := c.GetCronReservationWithResponse(ctx, &generated.GetCronReservationRequestOptions{PathParams: &generated.GetCronReservationPath{ProjectID: id, CronUID: job}, Query: &generated.GetCronReservationQuery{OccurrenceKey: key}})
			if wire == nil {
				return nil, externalCLITransportError(wire, err)
			}
			return cronCLIResponse(wire.StatusCode, wire.Body, err)
		})
	}
	return cmd
}
