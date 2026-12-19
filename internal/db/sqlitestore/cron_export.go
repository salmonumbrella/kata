package sqlitestore

import (
	"context"
	"iter"

	"go.kenn.io/kata/internal/db"
)

// ExportCronJobs streams portable job definitions for export.
func (s *Store) ExportCronJobs(ctx context.Context, filter db.ExportFilter) iter.Seq2[db.CronJobExport, error] {
	return db.ExportCronJobsSQL(ctx, s.readQ.QueryContext, filter)
}

// ExportCronWorkflows streams portable workflow definitions for export.
func (s *Store) ExportCronWorkflows(ctx context.Context, filter db.ExportFilter) iter.Seq2[db.CronWorkflowExport, error] {
	return db.ExportCronWorkflowsSQL(ctx, s.readQ.QueryContext, filter)
}

// ExportCronRuns streams attributed run history for export.
func (s *Store) ExportCronRuns(ctx context.Context, filter db.ExportFilter) iter.Seq2[db.CronRunExport, error] {
	return db.ExportCronRunsSQL(ctx, s.readQ.QueryContext, filter)
}

// ExportCronReservations streams the full owner ledger.
func (s *Store) ExportCronReservations(ctx context.Context) iter.Seq2[db.CronReservationExport, error] {
	return db.ExportCronReservationsSQL(ctx, s.readQ.QueryContext)
}
