package cron

import (
	"slices"
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/stretchr/testify/require"
)

func TestCompareOccurrences(t *testing.T) {
	ten := at(t, "2026-06-01T10:00:00Z")
	job := adapterJob(t, Trigger{Kind: "cron", Cron: "*/5 * * * *", Timezone: "UTC"})
	job.GraceSeconds = 60
	base := OccurrenceInput{
		ProjectID: 1, JobUID: "job", DefinitionEventUID: "current", Definition: job,
		EffectiveAfter:   ten.Add(-time.Hour),
		OccurrenceWindow: OccurrenceWindow{Since: ten, Until: ten.Add(10 * time.Minute), AsOf: ten.Add(24 * time.Hour)},
	}
	run := OccurrenceRun{
		ProjectID: 1, JobUID: "job", DefinitionEventUID: "current", UID: "second",
		OccurrenceKey: new("2026-06-01T10:05:00Z"), Status: "succeeded",
		StartedAt:  new(ten.Add(5*time.Minute + 2*time.Second)),
		RecordedAt: ten.Add(6 * time.Minute), UpdatedAt: ten.Add(7 * time.Minute),
	}
	compare := func(t *testing.T, in OccurrenceInput) OccurrenceReport {
		t.Helper()
		out, err := CompareOccurrences(in)
		require.NoError(t, err)
		return out
	}

	t.Run("grace is inclusive and zero is literal", func(t *testing.T) {
		in := base
		in.Until = ten.Add(time.Second)
		for _, grace := range []int64{60, 0} {
			in.Definition.GraceSeconds = grace
			deadline := ten.Add(time.Duration(grace) * time.Second)
			if grace > 0 {
				in.AsOf = deadline
				got := compare(t, in)
				require.Len(t, got.Slots, 1)
				require.Equal(t, "within_grace", got.Slots[0].State)
			}
			in.AsOf = deadline.Add(time.Second)
			got := compare(t, in)
			require.Len(t, got.Slots, 1)
			require.Equal(t, "unreported", got.Slots[0].State)
			require.Equal(t, deadline, got.Slots[0].Deadline)
			require.Empty(t, got.Slots[0].Attempts)
		}
	})

	t.Run("delayed evidence fills only its exact slot", func(t *testing.T) {
		in := base
		in.Runs = []OccurrenceRun{run}
		got := compare(t, in)
		require.Equal(t, "complete", got.Coverage)
		require.Len(t, got.Slots, 2)
		require.Equal(t, "unreported", got.Slots[0].State)
		require.Equal(t, "reported", got.Slots[1].State)
		require.Len(t, got.Slots[1].Attempts, 1)
		second := got.Slots[1].Attempts[0]
		require.Equal(t, "scheduled", second.Trigger)
		require.True(t, second.TriggerDerived)
		require.Equal(t, new(2.0), second.StartDelaySeconds)
		require.Equal(t, run.UpdatedAt, second.UpdatedAt)

		late := run
		late.UID, late.OccurrenceKey, late.Trigger = "late", new("2026-06-01T03:00:00-07:00"), "catchup"
		late.StartedAt, late.RecordedAt, late.UpdatedAt = nil, in.AsOf, in.AsOf
		in.Runs = append(in.Runs, late)
		got = compare(t, in)
		require.Equal(t, "reported", got.Slots[0].State)
		require.Len(t, got.Slots[0].Attempts, 1)
		first := got.Slots[0].Attempts[0]
		require.Equal(t, "late", first.UID)
		require.Nil(t, first.StartedAt)
		require.Nil(t, first.StartDelaySeconds)
		require.Equal(t, in.AsOf, first.RecordedAt)
		require.Equal(t, "second", got.Slots[1].Attempts[0].UID)
	})

	t.Run("attempts retain independent outcomes and stable order", func(t *testing.T) {
		in := base
		in.Definition.TimeoutSeconds = 30
		statuses := []string{"cancelled", "failed", "running", "skipped", "succeeded", "unknown"}
		for _, status := range statuses {
			r := run
			r.UID, r.Status = status, status
			if status == "skipped" {
				r.StartedAt, r.Trigger, r.DropReason = nil, "scheduled", "overlap_skipped"
			}
			in.Runs = append(in.Runs, r)
		}
		got := compare(t, in)
		attempts := got.Slots[1].Attempts
		require.Len(t, attempts, 6)
		for i, status := range statuses {
			require.Equal(t, status, attempts[i].Status)
		}
		require.True(t, attempts[2].Staleness.Stale)
		require.Equal(t, "overlap_skipped", attempts[3].DropReason)
		slices.Reverse(in.Runs)
		require.Equal(t, got, compare(t, in))
	})

	t.Run("a keyed drop needs no start or invented trigger", func(t *testing.T) {
		in, r := base, run
		r.DropReason, r.Status, r.StartedAt = "catchup_missed", "skipped", nil
		in.Runs = []OccurrenceRun{r}
		got := compare(t, in)
		require.Equal(t, "reported", got.Slots[1].State)
		require.Equal(t, "catchup_missed", got.Slots[1].Attempts[0].DropReason)
		require.Empty(t, got.Slots[1].Attempts[0].Trigger)
	})

	t.Run("requests and unrelated evidence stay out", func(t *testing.T) {
		in := base
		for _, edit := range []func(*OccurrenceRun){
			func(r *OccurrenceRun) { r.ProjectID++ },
			func(r *OccurrenceRun) { r.JobUID = "different" },
			func(r *OccurrenceRun) { r.DefinitionEventUID = "old" },
			func(r *OccurrenceRun) { r.Trigger = "request" },
			func(r *OccurrenceRun) { r.OccurrenceKey = new("manual:button") },
			func(r *OccurrenceRun) { r.OccurrenceKey = new("request:button") },
			func(r *OccurrenceRun) { r.OccurrenceKey = new("2026-06-01T10:10:00Z") },
		} {
			r := run
			edit(&r)
			in.Runs = append(in.Runs, r)
		}
		require.Equal(t, compare(t, base), compare(t, in))
	})

	t.Run("uncertain provenance never fills a nearby slot", func(t *testing.T) {
		for _, edit := range []func(*OccurrenceRun){
			func(r *OccurrenceRun) { r.Trigger, r.OccurrenceKey = "scheduled", new("manual:button") },
			func(r *OccurrenceRun) { r.Trigger, r.OccurrenceKey = "catchup", nil },
			func(r *OccurrenceRun) { r.OccurrenceKey = new("batch-1") },
			func(r *OccurrenceRun) { r.Trigger, r.OccurrenceKey = "scheduled", new("2026-06-01T10:05:01Z") },
			func(r *OccurrenceRun) { r.OccurrenceKey = new("2026-06-01T10:05:00.0000000001Z") },
			func(r *OccurrenceRun) { r.DefinitionEventUID = "" },
			func(r *OccurrenceRun) { r.StartedAt = nil },
		} {
			in, r := base, run
			edit(&r)
			in.Runs = []OccurrenceRun{r}
			got := compare(t, in)
			require.Equal(t, "incomplete", got.Coverage)
			require.Contains(t, got.Reasons, "ambiguous")
			require.Equal(t, 1, got.Unmatched)
			require.Equal(t, "unknown", got.Slots[1].State)
			require.Empty(t, got.Slots[1].Attempts)
		}
	})

	t.Run("known observations survive incomplete history", func(t *testing.T) {
		for _, reason := range []string{"pruned", "replica", "candidate_limit"} {
			in := base
			in.IncompleteReasons, in.Runs = []string{reason}, []OccurrenceRun{run}
			got := compare(t, in)
			require.Equal(t, "incomplete", got.Coverage)
			require.Contains(t, got.Reasons, reason)
			require.Equal(t, "unknown", got.Slots[0].State)
			require.Equal(t, "reported", got.Slots[1].State)
		}
	})

	t.Run("edits and passover exclude the boundary", func(t *testing.T) {
		in := base
		in.EffectiveAfter = ten
		got := compare(t, in)
		require.Len(t, got.Slots, 1)
		require.Equal(t, ten.Add(5*time.Minute), got.Slots[0].ScheduledAt)
		in.Controls.Passover = new(ten.Add(5 * time.Minute))
		require.Empty(t, compare(t, in).Slots)
		in.EffectiveAfter = time.Time{}
		in.Controls = PreviewControls{}
		require.Equal(t, "unknown", compare(t, in).Slots[0].State)
	})

	t.Run("no adapter anchor or delivery", func(t *testing.T) {
		for _, tc := range []struct {
			reason string
			edit   func(*OccurrenceInput)
		}{
			{"unsupported", func(in *OccurrenceInput) { in.Definition.Trigger = Trigger{Kind: "interval", IntervalSeconds: 60} }},
			{"unavailable", func(in *OccurrenceInput) { in.Definition.Trigger.Timezone = "Local" }},
			{"paused", func(in *OccurrenceInput) { in.Definition.Enabled = false }},
			{"project_paused", func(in *OccurrenceInput) { in.Controls.ProjectPaused = true }},
			{"unavailable", func(in *OccurrenceInput) { in.Controls.PassoverInvalid = true }},
			{"native", func(in *OccurrenceInput) { in.Definition = nativeJob(t) }},
		} {
			in := base
			tc.edit(&in)
			got := compare(t, in)
			require.Empty(t, got.Slots)
			require.NotEqual(t, "complete", got.Coverage)
			require.Contains(t, got.Reasons, tc.reason)
		}
	})

	t.Run("once and half open bounds", func(t *testing.T) {
		in := base
		in.Definition.Trigger = Trigger{Kind: "once", At: "2026-06-01T12:00:00+02:00"}
		got := compare(t, in)
		require.Len(t, got.Slots, 1)
		require.Equal(t, ten, got.Slots[0].ScheduledAt)
		in.Definition.Trigger.At = "2026-06-01T10:10:00Z"
		require.Empty(t, compare(t, in).Slots)
	})

	t.Run("fall back retains both absolute instants", func(t *testing.T) {
		in := base
		in.Definition.Trigger = Trigger{Kind: "cron", Cron: "30 1 * * *", Timezone: "America/New_York"}
		in.Since = at(t, "2026-11-01T05:00:00Z")
		in.Until, in.AsOf = in.Since.Add(2*time.Hour), in.Since.Add(3*time.Hour)
		got := compare(t, in)
		require.Len(t, got.Slots, 2)
		require.Equal(t, "2026-11-01T01:30:00-04:00", got.Slots[0].Local)
		require.Equal(t, "2026-11-01T01:30:00-05:00", got.Slots[1].Local)
		require.Equal(t, at(t, "2026-11-01T06:30:00Z"), got.Slots[1].ScheduledAt)
	})

	t.Run("bounded comparison gives a continuation without false gaps", func(t *testing.T) {
		in := base
		in.Definition.Trigger.Cron = "* * * * *"
		in.Until = in.AsOf
		got := compare(t, in)
		require.Len(t, got.Slots, 500)
		require.True(t, got.Truncated)
		require.Equal(t, new(at(t, "2026-06-01T18:20:00Z")), got.NextSince)
		require.Equal(t, "unknown", got.Slots[0].State)
		in.Until = *got.NextSince
		full := compare(t, in)
		require.Len(t, full.Slots, 500)
		require.False(t, full.Truncated)
		require.Nil(t, full.NextSince)
		require.Equal(t, "unreported", full.Slots[0].State)
	})

	t.Run("invalid window", func(t *testing.T) {
		for _, until := range []time.Time{ten, ten.Add(-time.Second), ten.Add(24*time.Hour + time.Nanosecond), {}} {
			in := base
			in.Until, in.AsOf = until, ten.Add(48*time.Hour)
			_, err := CompareOccurrences(in)
			require.ErrorIs(t, err, ErrInvalid)
		}
		in := base
		in.AsOf = in.Until.Add(-time.Nanosecond)
		_, err := CompareOccurrences(in)
		require.ErrorIs(t, err, ErrInvalid)
	})
}
