package tickticksync

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/issuesync"
)

func TestTickTickRepeatRollover(t *testing.T) {
	for _, mode := range []string{"one-way", "two-way"} {
		for _, tc := range []struct{ rule, field string }{
			{"RRULE:FREQ=DAILY", "dueDate"},
			{"RRULE:FREQ=DAILY;X-TICKTICK-FROM=COMPLETION", "startDate"},
		} {
			t.Run(mode+"/"+tc.field, func(t *testing.T) {
				ctx := t.Context()
				store, b := adapterDB(t)
				raw, err := EncodeConfig(Config{ProjectID: b.RemoteID, StatusSync: mode, TitlePrefix: new(false)})
				require.NoError(t, err)
				b, err = store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: b.ProjectID, Provider: b.Provider, SourceKey: b.SourceKey, RemoteID: b.RemoteID, DisplayName: b.DisplayName, Config: raw, IntervalSeconds: 300})
				require.NoError(t, err)
				const project = `{"id":"project-1","kind":"TASK","permission":"write"}`
				date := "2026-03-09T09:00:00.000-0700"
				status := 0
				extra := ""
				var readDate string
				client, now := testClient(t, func(req *http.Request) (*http.Response, error) {
					require.Equal(t, http.MethodGet, req.Method)
					task := fmt.Sprintf(`{"id":"task-1","projectId":"project-1","title":"Task","status":%d,"repeatFlag":%q,"%s":%q,"timeZone":"America/Los_Angeles"}`, status, tc.rule, tc.field, date)
					switch {
					case strings.HasSuffix(req.URL.Path, "/data"):
						return reply(200, `{"project":`+project+`,"tasks":[`+task+extra+`]}`), nil
					case strings.HasSuffix(req.URL.Path, "/task/task-1"):
						if readDate != "" {
							task = strings.Replace(task, date, readDate, 1)
						}
						return reply(200, task), nil
					case strings.HasSuffix(req.URL.Path, "/task/task-2"):
						return reply(200, extra[1:]), nil
					default:
						return reply(200, project), nil
					}
				})
				*now = time.Now().UTC().Add(-time.Minute)
				runner := NewRunner(RunnerConfig{Store: store, Fetcher: client, Clock: func() time.Time { return *now }})
				sync := func() {
					t.Helper()
					_, err := runner.RunOnce(ctx, b.ID)
					require.NoError(t, err)
					*now = now.Add(2 * time.Minute)
				}
				sync()
				issue := mappedIssue(t, store, b, "task-1")
				closeIssue := func() {
					_, _, _, err := store.CloseIssueWithEvents(ctx, issue.ID, "done", "worker", "Completed task", nil)
					require.NoError(t, err)
				}
				pending := func() *string {
					var uid *string
					require.NoError(t, store.QueryRowContext(ctx, `SELECT pending_event_uid FROM import_mappings WHERE issue_id=?`, issue.ID).Scan(&uid))
					return uid
				}
				syncClosed := func() {
					t.Helper()
					if mode == "two-way" {
						_, err = runner.RunOnce(ctx, b.ID)
						require.True(t, issuesync.IsBlockedStatusWarning(err))
						*now = now.Add(time.Minute)
					} else {
						sync()
					}
					require.Equal(t, "closed", mappedIssue(t, store, b, "task-1").Status)
				}
				closeIssue()
				// A newer writer's version must survive an older reader,
				// even if TickTick now reports the final completion.
				pendingBefore := pending()
				if mode == "two-way" {
					require.NotNil(t, pendingBefore)
				}
				if tc.field == "startDate" {
					status = 2
				}
				_, err = store.ExecContext(ctx, `UPDATE import_mappings SET observed_status=replace(observed_status,'repeat|1|','repeat|2|') WHERE issue_id=?`, issue.ID)
				require.NoError(t, err)
				_, err = runner.RunOnce(ctx, b.ID)
				require.ErrorContains(t, err, "unsupported TickTick occurrence")
				require.Equal(t, pendingBefore, pending())
				var saved string
				require.NoError(t, store.QueryRowContext(ctx, `SELECT observed_status FROM import_mappings WHERE issue_id=?`, issue.ID).Scan(&saved))
				require.True(t, strings.HasPrefix(saved, "repeat|2|"))
				status = 0
				_, err = store.ExecContext(ctx, `UPDATE import_mappings SET observed_status=replace(observed_status,'repeat|2|','repeat|1|') WHERE issue_id=?`, issue.ID)
				require.NoError(t, err)
				*now = now.Add(time.Minute)
				if tc.field == "startDate" {
					// Before occurrence tracking, a recurring open task had
					// the same raw value as an ordinary open task.
					_, err = store.ExecContext(ctx, `UPDATE import_mappings SET observed_status='0' WHERE issue_id=?`, issue.ID)
					require.NoError(t, err)
					syncClosed()
				}
				// Moving a date earlier updates the baseline without reopening.
				// The next occurrence is still earlier than the original date.
				date = "2026-03-07T09:00:00.000-0800"
				syncClosed()
				date = "2026-03-08T09:00:00.000-0700"
				sync()
				next := mappedIssue(t, store, b, "task-1")
				require.Equal(t, issue.ID, next.ID)
				require.Equal(t, "open", next.Status)
				require.Contains(t, next.Body, date)
				require.Nil(t, pending())
				sync()
				require.Equal(t, next.Revision, mappedIssue(t, store, b, "task-1").Revision)
				closeIssue()
				if mode == "two-way" {
					// The collection has moved on, but the individual read
					// still shows this occurrence. Keep the close pending.
					readDate = date
					date = "2026-03-09T09:00:00.000-0700"
					_, err = runner.RunOnce(ctx, b.ID)
					require.True(t, issuesync.IsBlockedStatusWarning(err))
					require.NotNil(t, pending())
					readDate = ""
					*now = now.Add(time.Minute)
				} else {
					sync()
				}
				require.Equal(t, "closed", mappedIssue(t, store, b, "task-1").Status)
				status = 2
				extra = `,{"id":"task-2","projectId":"project-1","title":"New task","status":0}`
				sync()
				sync()
				require.Nil(t, pending())
				require.Equal(t, "closed", mappedIssue(t, store, b, "task-1").Status)
				require.Equal(t, "open", mappedIssue(t, store, b, "task-2").Status)
				all, err := store.ListIssues(ctx, db.ListIssuesParams{ProjectID: b.ProjectID})
				require.NoError(t, err)
				require.Len(t, all, 2)
			})
		}
	}
}

// Changing the display offset or moving a task earlier does not advance it.
func TestTickTickOccurrenceIdentity(t *testing.T) {
	task := Task{Status: new(0), DueDate: "2026-03-08T09:00:00.000-0700", TimeZone: "America/Los_Angeles"}
	require.Equal(t, "0", taskStatusRaw(task))
	task.RepeatFlag = "RRULE:FREQ=DAILY"
	prior := taskStatusRaw(task)
	task.DueDate = "2026-03-08T16:00:00Z"
	task.TimeZone = "UTC"
	require.Equal(t, prior, taskStatusRaw(task))
	task.DueDate = "2026-03-07T16:00:00Z"
	require.False(t, occurrenceAdvanced(prior, new(taskStatusRaw(task))))
	task.DueDate = "2026-03-09T16:00:00Z"
	require.True(t, occurrenceAdvanced(prior, new(taskStatusRaw(task))))
	require.False(t, occurrenceAdvanced(prior+"|unknown", new(taskStatusRaw(task))))
	task.RepeatFlag = ""
	require.Equal(t, "0", taskStatusRaw(task))
}

func TestTickTickStartEditKeepsDatedOccurrence(t *testing.T) {
	task := Task{Status: new(0), RepeatFlag: "RRULE:FREQ=DAILY", StartDate: "2026-03-08T08:00:00Z", DueDate: "2026-03-08T12:00:00Z"}
	prior := taskStatusRaw(task)
	task.StartDate = "2026-03-08T09:00:00Z"
	require.False(t, occurrenceAdvanced(prior, new(taskStatusRaw(task))))
	task.DueDate = ""
	require.False(t, occurrenceAdvanced(prior, new(taskStatusRaw(task))))
}
