package db

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"
	"time"

	"go.kenn.io/kata/internal/cron"
)

const (
	occurrenceJobLimit = 100
	occurrenceRunLimit = 1000
)

func (a CronSQL) occurrenceInputs(ctx context.Context, project Project, q OccurrenceQuery) ([]cron.OccurrenceInput, error) {
	query := cronDefinitionRead(true) + " WHERE d.project_id=$1 AND d.deleted_at IS NULL"
	args := []any{project.ID}
	if q.JobUIDs != nil {
		places := make([]string, len(q.JobUIDs))
		for i, id := range q.JobUIDs {
			args = append(args, strings.ToUpper(id))
			places[i] = fmt.Sprintf("$%d", len(args))
		}
		query += " AND d.uid IN (" + strings.Join(places, ",") + ")"
	}
	rows, err := a.readCronRows(ctx, query+fmt.Sprintf(" ORDER BY d.name,d.uid LIMIT %d", occurrenceJobLimit+1), args...)
	if err != nil {
		return nil, err
	}
	if len(rows) > occurrenceJobLimit {
		return nil, fmt.Errorf("%w: attention supports at most %d jobs per project; use kata cron job occurrences UID --since TIME --until TIME", cron.ErrInvalid, occurrenceJobLimit)
	}
	inputs := make([]cron.OccurrenceInput, len(rows))
	if len(rows) == 0 {
		return inputs, nil
	}
	authority, role, err := recurringAuthority(ctx, a.Query, project.ID)
	if err != nil {
		return nil, err
	}
	history, err := a.occurrenceHistory(ctx, q)
	if err != nil {
		return nil, err
	}
	paused := CronProjectPauseFromMetadata(project.Metadata) != nil
	for i, row := range rows {
		job, err := jobFromRow(row)
		if err != nil {
			return nil, err
		}
		in := cron.OccurrenceInput{
			OccurrenceWindow: q.OccurrenceWindow, ProjectID: project.ID, JobUID: job.UID, DefinitionEventUID: job.DefinitionEventUID,
			JobName: job.Name, Definition: job.Definition, EffectiveAfter: job.UpdatedAt, Controls: cron.PreviewControls{ProjectPaused: paused},
		}
		if cutoff := CronPassoverFromMetadata(project.Metadata, job.UID); cutoff != nil {
			in.Controls.Passover, in.Controls.PassoverInvalid = &cutoff.Through, cutoff.Invalid
		}
		switch {
		case !authority && role == FederationRoleHub:
			in.IncompleteReasons = append(in.IncompleteReasons, "binding_disabled")
		case !authority:
			in.IncompleteReasons = append(in.IncompleteReasons, "replica")
		case job.UpdatedBy == nil:
			// A snapshot can retain the winning UID without its original event.
			in.IncompleteReasons = append(in.IncompleteReasons, "history_unavailable")
		}
		if job.Revision > 1 && !job.UpdatedAt.Before(q.Since) {
			in.IncompleteReasons = append(in.IncompleteReasons, "definition_changed")
		}
		if history.resume.After(in.EffectiveAfter) && (in.Controls.Passover == nil || history.resume.After(*in.Controls.Passover)) {
			in.EffectiveAfter = history.resume
			in.IncompleteReasons = append(in.IncompleteReasons, "project_resumed")
		}
		if history.pruned[job.UID] || history.pruned[""] {
			in.IncompleteReasons = append(in.IncompleteReasons, "pruned")
		}
		inputs[i] = in
	}
	return inputs, a.occurrenceRuns(ctx, q, inputs)
}

type occurrenceHistory struct {
	resume time.Time
	pruned map[string]bool
}

// A prune audit identifies jobs, but carries no occurrence keys. Any prune
// since the start of the requested period could have removed a late receipt.
// Only a retained change to cron.pause bounds a past pause without a cutoff.
func (a CronSQL) occurrenceHistory(ctx context.Context, q OccurrenceQuery) (occurrenceHistory, error) {
	h := occurrenceHistory{pruned: make(map[string]bool)}
	rows, err := a.Query.QueryContext(ctx, `SELECT type,created_at,payload FROM events WHERE project_id=$1
		AND type IN ('project.metadata_updated','project.cron_runs_pruned') AND created_at >= $2`, q.ProjectID, q.Since.UTC().Format(time.DateOnly))
	if err != nil {
		return h, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var kind, payload string
		var at time.Time
		if err := rows.Scan(&kind, cronTime{&at}, &payload); err != nil {
			return h, err
		}
		if at.Before(q.Since) {
			continue
		}
		var event struct {
			Diff   map[string]jsontext.Value `json:"diff"`
			Groups []struct {
				JobUID string `json:"job_uid"`
			} `json:"groups"`
		}
		if err := json.Unmarshal([]byte(payload), &event); err != nil {
			return h, err
		}
		if kind == "project.metadata_updated" {
			_, discarded := event.Diff[CronPassoverMetadataKey]
			if _, changed := event.Diff[CronProjectPauseMetadataKey]; changed && !discarded && at.After(h.resume) {
				h.resume = at
			}
			continue
		}
		if len(event.Groups) == 0 {
			h.pruned[""] = true
		}
		for _, group := range event.Groups {
			if group.JobUID != "" {
				h.pruned[group.JobUID] = true
			}
		}
	}
	return h, rows.Err()
}

// After separating fractional seconds, interpret the wall clock at UTC and
// subtract the numeric offset. The two databases reject different subsets of
// valid RFC 3339 offsets. Leave malformed keys NULL for the exact Go matcher.
func (a CronSQL) occurrenceSecondSQL() string {
	// Reject dates such as February 30 even if SQLite can normalize them.
	valid := `strftime('%Y-%m-%dT%H:%M:%S',substr(whole,1,19),'+0 seconds')=substr(whole,1,19)
		AND (substr(whole,20)='Z' OR (substr(whole,20) GLOB '[+-][0-9][0-9]:[0-5][0-9]' AND substr(whole,21,2)<='23'))`
	epoch := `unixepoch(substr(whole,1,19))`
	if a.Postgres {
		valid = `whole ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}T([01][0-9]|2[0-3]):[0-5][0-9]:[0-5][0-9](Z|[+-]([01][0-9]|2[0-3]):[0-5][0-9])$'
			AND pg_input_is_valid(substr(whole,1,19),'timestamp')`
		epoch = `EXTRACT(EPOCH FROM substr(whole,1,19)::timestamp)::bigint`
	}
	return `CASE WHEN ` + valid + ` THEN ` + epoch + ` -
		CASE WHEN substr(whole,20)='Z' THEN 0 ELSE
			(CASE WHEN substr(whole,20,1)='-' THEN -1 ELSE 1 END) *
			(CAST(substr(whole,21,2) AS INTEGER)*3600 + CAST(substr(whole,24,2) AS INTEGER)*60)
		END END`
}

// Rank candidates separately per job before fetching the evidence. A busy
// neighbor cannot hide a quiet job. No receipt time limits the scheduled key.
func (a CronSQL) occurrenceRuns(ctx context.Context, q OccurrenceQuery, inputs []cron.OccurrenceInput) error {
	byUID := make(map[string]*cron.OccurrenceInput, len(inputs))
	last := q.Until.Add(-time.Nanosecond)
	args := []any{q.ProjectID, q.Since.Unix(), q.Since.Nanosecond(), last.Unix(), last.Nanosecond(), occurrenceRunLimit + 1}
	var places []string
	for i := range inputs {
		in := &inputs[i]
		kind := in.Definition.Trigger.Kind
		if !in.Definition.Enabled || in.Controls.ProjectPaused || in.Controls.PassoverInvalid ||
			(kind != "cron" && kind != "once") || cron.IsRecurringIssueJob(in.Definition) {
			continue
		}
		byUID[in.JobUID] = in
		args = append(args, in.JobUID)
		places = append(places, fmt.Sprintf("$%d", len(args)))
	}
	if len(places) == 0 {
		return nil
	}
	// Keep explicit requests and unambiguous legacy requests out of the
	// budget. A contrary explicit trigger must reach RunTrigger. Only the
	// first 8 + 64 + 1 characters can establish a legacy reason line.
	summary := "r.summary_json"
	if a.Postgres {
		summary += "::jsonb"
	}
	// Split off the fractional digits before asking either database to parse
	// a timestamp. Both can round subsecond keys into the next second.
	query := `WITH scoped AS (
		SELECT r.uid,r.job_uid,r.created_at,r.occurrence_key,COALESCE(` + summary + `->>'trigger','') AS trigger,
			CASE WHEN substr(r.occurrence_key,20,1)='.' THEN
				CASE WHEN substr(r.occurrence_key,length(r.occurrence_key))='Z' THEN substr(r.occurrence_key,21,length(r.occurrence_key)-21)
					WHEN length(r.occurrence_key)>=27 THEN substr(r.occurrence_key,21,length(r.occurrence_key)-26)
					ELSE '' END
			END AS fraction
		FROM cron_runs r JOIN cron_jobs j ON j.project_id=r.project_id AND j.uid=r.job_uid AND j.definition_event_uid=r.definition_event_uid
		WHERE r.project_id=$1 AND r.job_uid IN (` + strings.Join(places, ",") + `)
	), normalized AS (
		SELECT *, CASE WHEN fraction IS NULL THEN occurrence_key
			WHEN fraction<>'' AND rtrim(fraction,'0123456789')='' AND length(rtrim(fraction,'0'))<=9
			THEN substr(occurrence_key,1,19)||substr(occurrence_key,21+length(fraction)) END AS whole
		FROM scoped
	), ranked AS (
		SELECT uid,trigger,ROW_NUMBER() OVER (PARTITION BY job_uid ORDER BY created_at DESC,uid DESC) AS n
		FROM normalized WHERE trigger<>'request' AND (trigger<>'' OR occurrence_key IS NULL OR
			NOT ((substr(occurrence_key,1,7)='manual:' AND length(occurrence_key)>7)
			OR (substr(occurrence_key,1,8)='request:' AND length(occurrence_key)>8)))
		AND COALESCE((` + a.occurrenceSecondSQL() + `,
			CASE WHEN whole IS NOT NULL THEN CAST(substr(COALESCE(fraction,'')||'000000000',1,9) AS INTEGER) END)
			BETWEEN ($2,$3) AND ($4,$5),TRUE)
	)
	SELECT r.uid,r.job_uid,r.occurrence_key,r.status,ranked.trigger,COALESCE(` + summary + `->>'reason',''),
		COALESCE(substr(` + summary + `->>'message',1,73),''),r.created_at,r.started_at,r.updated_at,n
	FROM ranked JOIN cron_runs r ON r.uid=ranked.uid WHERE n<=$6`
	rows, err := a.Query.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var run cron.OccurrenceRun
		var summary cron.Summary
		var n int
		if err := rows.Scan(&run.UID, &run.JobUID, &run.OccurrenceKey, &run.Status, &run.Trigger, &summary.Reason, &summary.Message, cronTime{&run.RecordedAt}, cronOptionalTime{&run.StartedAt}, cronTime{&run.UpdatedAt}, &n); err != nil {
			return err
		}
		in := byUID[run.JobUID]
		if in == nil {
			return fmt.Errorf("cron run %s has no matching job in the selected snapshot", run.UID)
		}
		if n > occurrenceRunLimit {
			in.IncompleteReasons = append(in.IncompleteReasons, "candidate_limit")
			continue
		}
		run.ProjectID, run.DefinitionEventUID = q.ProjectID, in.DefinitionEventUID
		if reason, ok := cron.RunReason(summary); ok && cron.DropReason(reason) {
			run.DropReason = reason
		}
		in.Runs = append(in.Runs, run)
	}
	return rows.Err()
}
