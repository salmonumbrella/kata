package main

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/textsafe"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

func (o cronCLIOptions) callOccurrences(ctx context.Context, c *kataclient.Client, projectID int64) ([]byte, error) {
	resp, err := c.GetCronJobOccurrencesWithResponse(ctx, &generated.GetCronJobOccurrencesRequestOptions{
		PathParams: &generated.GetCronJobOccurrencesPath{ProjectID: projectID, CronUID: o.identity},
		Query:      &generated.GetCronJobOccurrencesQuery{Since: o.since, Until: o.until},
	})
	if resp == nil {
		return nil, externalCLITransportError(resp, err)
	}
	// Partial hosts may lack the route despite a recent schema version.
	// Preserve structured not-found and permission responses from Kata.
	if resp.StatusCode == http.StatusNotFound && resp.JSONDefault == nil ||
		resp.StatusCode == http.StatusOK && (resp.JSON200 == nil || resp.JSON200.Coverage == "") ||
		resp.StatusCode == http.StatusNotImplemented || resp.StatusCode == http.StatusMethodNotAllowed {
		return nil, &cliError{Kind: kindValidation, Code: "cron_occurrences_unsupported", ExitCode: ExitValidation, Message: "scheduled run evidence is unsupported by this daemon"}
	}
	return cronCLIResponse(resp.StatusCode, resp.Body, err)
}

// emitOccurrenceRows keeps one line per slot. JSON retains every attempt.
func emitOccurrenceRows(out io.Writer, raw []byte) error {
	var report cron.OccurrenceReport
	if err := json.Unmarshal(raw, &report); err != nil {
		return fmt.Errorf("decode cron occurrences: %w", err)
	}
	const stamp = time.RFC3339Nano
	var line strings.Builder
	fmt.Fprintf(&line, "job=%s definition=%s since=%s until=%s as_of=%s coverage=%s unmatched=%d truncated=%t",
		report.JobUID, report.DefinitionEventUID, report.Since.Format(stamp), report.Until.Format(stamp), report.AsOf.Format(stamp),
		report.Coverage, report.Unmatched, report.Truncated)
	if len(report.Reasons) > 0 {
		fmt.Fprintf(&line, " reasons=%s", strings.Join(report.Reasons, ","))
	}
	if report.NextSince != nil {
		fmt.Fprintf(&line, " next_since=%s", report.NextSince.Format(stamp))
	}
	if slices.Contains(report.Reasons, "native") {
		fmt.Fprintf(&line, " | kata cron job show %s --why", report.JobUID)
	}
	if _, err := fmt.Fprintln(out, textsafe.Line(line.String())); err != nil {
		return err
	}
	const limit = 3
	for _, slot := range report.Slots {
		line.Reset()
		state := slot.State
		if state == "unreported" {
			state = "no report recorded"
		}
		fmt.Fprintf(&line, "%s local=%s deadline=%s %s", slot.ScheduledAt.Format(stamp), slot.Local, slot.Deadline.Format(stamp), state)
		for _, attempt := range slot.Attempts[:min(limit, len(slot.Attempts))] {
			writeOccurrenceAttempt(&line, attempt)
		}
		if omitted := len(slot.Attempts) - limit; omitted > 0 {
			fmt.Fprintf(&line, " omitted=%d", omitted)
		}
		if _, err := fmt.Fprintln(out, textsafe.Line(line.String())); err != nil {
			return err
		}
	}
	return nil
}

func writeOccurrenceAttempt(line *strings.Builder, attempt cron.OccurrenceAttempt) {
	const stamp = time.RFC3339Nano
	fmt.Fprintf(line, " | %s", attempt.Status)
	if attempt.Trigger != "" {
		fmt.Fprintf(line, " trigger=%s", attempt.Trigger)
		if attempt.TriggerDerived {
			line.WriteString("(derived)")
		}
	}
	if attempt.DropReason != "" {
		fmt.Fprintf(line, " reason=%s", attempt.DropReason)
	}
	if attempt.StartedAt != nil && attempt.StartDelaySeconds != nil {
		fmt.Fprintf(line, " started=%s delay_s=%g", attempt.StartedAt.Format(stamp), *attempt.StartDelaySeconds)
	}
	fmt.Fprintf(line, " recorded=%s updated=%s", attempt.RecordedAt.Format(stamp), attempt.UpdatedAt.Format(stamp))
	if stale := attempt.Staleness; stale != nil {
		fmt.Fprintf(line, " stale=%t stale_at=%s", stale.Stale, stale.StaleAt.Format(stamp))
	}
	fmt.Fprintf(line, " | kata cron run show %s --json", attempt.UID)
}
