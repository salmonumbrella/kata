package daemon_test

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

type attentionList struct {
	Attention struct {
		AsOf        time.Time `json:"as_of"`
		Total       int       `json:"total_jobs"`
		Incomplete  int       `json:"incomplete_jobs"`
		Unsupported int       `json:"unsupported_jobs"`
		Jobs        []struct {
			UID     string    `json:"job_uid"`
			Name    string    `json:"name"`
			Count   int       `json:"unreported_count"`
			First   time.Time `json:"first_unreported_at"`
			Command string    `json:"occurrences_command"`
		} `json:"jobs"`
	} `json:"attention"`
}

func TestCronAttention(t *testing.T) {
	ctx := t.Context()
	var now time.Time
	env := testenv.New(t, testenv.WithAuthToken("tok"), func(c *daemon.ServerConfig) { c.UIClock = func() time.Time { return now } })
	p := seedProject(t, env, "example-project")
	other := seedProject(t, env, "other-project")
	def := cronHTTPDefinition(t)
	def.Trigger = cron.Trigger{Kind: "cron", Cron: "*/5 * * * *", Timezone: "UTC"}
	def.GraceSeconds, def.Action.Prompt = 60, "private prompt"
	put := func(project int64, name string, d cron.JobDefinition) db.CronJob {
		t.Helper()
		job, _, err := env.DB.PutCronJob(ctx, db.PutCronJob{ProjectID: project, Name: name, Actor: "operator", Definition: d})
		require.NoError(t, err)
		return job
	}
	quiet := put(p.ID, "Quiet", def)
	later := put(p.ID, "Later", def)
	busy := put(p.ID, "Busy", def)
	ambiguous := put(p.ID, "Ambiguous", def)
	foreign := put(other.ID, "Foreign", def)
	paused := def
	paused.Enabled = false
	put(p.ID, "Paused", paused)
	parent, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Author: "operator", Title: "Recurring work"})
	require.NoError(t, err)
	native := cron.JobDefinition{Version: 1, Kind: "job", Enabled: true, Trigger: def.Trigger, Action: cron.Action{Kind: "notify", Recipient: "current-owner-or-author"}, Issue: &cron.IssuePolicy{Kind: "per-run", ParentUID: parent.UID, Title: "Inspect"}, Overlap: "allow", Catchup: "all"}
	last := put(p.ID, "Reminder", native)
	first := last.UpdatedAt.Truncate(time.Hour).Add(time.Hour)
	second := first.Add(5 * time.Minute)
	now = first.Add(10 * time.Minute)
	observe := func(job db.CronJob, key string) {
		t.Helper()
		_, err := env.DB.ObserveCronRun(ctx, db.ObserveCronRun{ProjectID: job.ProjectID, UID: cronHTTPUID(t), JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, Actor: "worker", Status: "succeeded", OccurrenceKey: &key, Summary: cron.Summary{Version: 1, Trigger: "scheduled", Message: "private output"}})
		require.NoError(t, err)
	}
	keys := []string{first.Format(time.RFC3339), second.Format(time.RFC3339)}
	observe(later, keys[1])
	observe(ambiguous, "opaque")
	observe(foreign, keys[0])
	for i := range 101 {
		observe(busy, keys[i%2])
	}
	path := fmt.Sprintf("/api/v1/projects/%d/cron/jobs", p.ID)
	bounds := "since=" + keys[0] + "&until=" + now.Format(time.RFC3339)
	read := func() attentionList {
		t.Helper()
		before, err := env.DB.MaxEventID(ctx)
		require.NoError(t, err)
		code, raw := cronHTTP(t, env, http.MethodGet, path+"?include=attention&"+bounds, nil)
		require.Equalf(t, 200, code, "%s", raw)
		for _, s := range []string{foreign.UID, busy.UID, ambiguous.UID, "private prompt", "private output"} {
			require.NotContains(t, string(raw), s)
		}
		var got attentionList
		require.NoError(t, json.Unmarshal(raw, &got))
		require.Equal(t, now, got.Attention.AsOf)
		require.Equal(t, 6, got.Attention.Total)
		require.Equal(t, 1, got.Attention.Incomplete)
		require.Equal(t, 2, got.Attention.Unsupported)
		after, err := env.DB.MaxEventID(ctx)
		require.NoError(t, err)
		require.Equal(t, before, after)
		return got
	}
	got := read().Attention
	require.Len(t, got.Jobs, 2)
	want := map[string]int{quiet.UID: 2, later.UID: 1}
	for _, row := range got.Jobs {
		require.Equal(t, want[row.UID], row.Count)
		delete(want, row.UID)
		require.NotEmpty(t, row.Name)
		require.Equal(t, first, row.First)
		require.Equal(t, fmt.Sprintf("kata cron job occurrences %s --since %s --until %s --project %d", row.UID, keys[0], now.Format(time.RFC3339), p.ID), row.Command)
		code, raw := cronHTTP(t, env, http.MethodGet, path+"/"+row.UID+"/occurrences?"+bounds, nil)
		require.Equal(t, 200, code)
		var single cron.OccurrenceReport
		require.NoError(t, json.Unmarshal(raw, &single))
		require.Equal(t, got.AsOf, single.AsOf)
		var missing []time.Time
		for _, slot := range single.Slots {
			if slot.State == "unreported" {
				missing = append(missing, slot.ScheduledAt)
			}
		}
		require.Len(t, missing, row.Count)
		require.Equal(t, row.First, missing[0])
	}
	require.Empty(t, want)
	for _, key := range keys {
		observe(quiet, key)
	}
	observe(later, keys[0])
	empty := read().Attention
	require.NotNil(t, empty.Jobs)
	require.Empty(t, empty.Jobs)
	code, raw := cronHTTP(t, env, http.MethodGet, path+"?status=succeeded", nil)
	require.Equal(t, 200, code)
	require.NotContains(t, string(raw), `"attention"`)
	require.Contains(t, string(raw), busy.UID)
}

func TestCronAttentionProjectLimitAndScope(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"), func(c *daemon.ServerConfig) {
		c.UIClock = func() time.Time { return time.Date(2026, 5, 1, 11, 0, 0, 0, time.UTC) }
	})
	p := seedProject(t, env, "example-project")
	path := fmt.Sprintf("/api/v1/projects/%d/cron/jobs", p.ID)
	bounds := "since=2026-05-01T10:00:00Z&until=2026-05-01T10:10:00Z"
	filter := "?include=attention&" + bounds
	for _, bad := range []string{
		path + "?include=attention", path + "?" + bounds, path + filter + "&status=failed",
		path + filter + "&include_deleted=true", path + filter + "&include=delivery",
		path + "?include=delivery,attention&" + bounds, path + filter + "&since=2026-05-01T10:00:00Z",
		path + filter + "&all=true", path + filter + "&project_ids=1", "/api/v1/cron/jobs" + filter,
		path + "?include=attention&since=2026-05-01T10:00:00Z&until=2026-05-01T11:00:01Z",
	} {
		code, raw := cronHTTP(t, env, http.MethodGet, bad, nil)
		require.Containsf(t, []int{400, 422}, code, "%s: %s", bad, raw)
	}
	code, raw := cronHTTP(t, env, http.MethodGet, path+filter, nil)
	require.Equalf(t, 200, code, "%s", raw)
	var empty attentionList
	require.NoError(t, json.Unmarshal(raw, &empty))
	require.Equal(t, 0, empty.Attention.Total)
	require.NotNil(t, empty.Attention.Jobs)
	require.Equal(t, "2026-05-01T11:00:00Z", empty.Attention.AsOf.Format(time.RFC3339))
	for n := 1; n <= 101; n++ {
		job, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: p.ID, Name: fmt.Sprintf("Job %03d", n), Actor: "worker", Definition: cronHTTPDefinition(t)})
		require.NoError(t, err)
		if n < 100 {
			continue
		}
		code, raw := cronHTTP(t, env, http.MethodGet, path+filter, nil)
		if n == 100 {
			require.Equalf(t, 200, code, "%s", raw)
			var out attentionList
			require.NoError(t, json.Unmarshal(raw, &out))
			require.Equal(t, 100, out.Attention.Total)
			continue
		}
		require.Equal(t, 400, code)
		require.Contains(t, string(raw), "100")
		require.Contains(t, string(raw), "kata cron job occurrences")
		code, raw = cronHTTP(t, env, http.MethodGet, path+"/"+job.UID+"/occurrences?"+bounds, nil)
		require.Equalf(t, 200, code, "%s", raw)
	}
}
