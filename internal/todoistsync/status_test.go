package todoistsync

import (
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/issuesync"
)

func statusSession(t *testing.T, f *apiFixture) (StatusSession, Config) {
	t.Helper()
	c := f.cfg()
	c.StatusSync = "two-way"
	s, err := f.client().ForRun(t.Context(), c)
	require.NoError(t, err)
	return s.(StatusSession), c
}

func admitAll() error { return nil }

// Contract: close and reopen each send one request, are verified by a fresh
// read, and a write that already matches Todoist sends nothing.
func TestStatusCloseVerifyAndReopen(t *testing.T) {
	f := newAPIFixture(t)
	s, c := statusSession(t, f)
	target := StatusTarget{ID: f.row.ID}
	before, err := s.ReadStatus(t.Context(), c, target)
	require.NoError(t, err)
	require.Equal(t, "open", before.Status)
	got, err := s.WriteStatus(t.Context(), c, target, "closed", admitAll)
	require.NoError(t, err)
	require.Equal(t, "closed", got.Status)
	require.NotNil(t, got.ClosedAt)
	require.True(t, got.Version.After(before.Version))
	_, err = s.WriteStatus(t.Context(), c, target, "closed", admitAll)
	require.NoError(t, err)
	require.Len(t, f.posts, 1)
	got, err = s.WriteStatus(t.Context(), c, target, "open", admitAll)
	require.NoError(t, err)
	require.Equal(t, "open", got.Status)
	require.Len(t, f.posts, 2)
}

// Contract: Kata refuses writes that Todoist would apply to more than the
// mapped task, and nothing is sent when delivery admission fails.
func TestStatusGuardsBeforeMutation(t *testing.T) {
	for _, kind := range []string{"recurring", "child cascade", "ancestor cascade", "archived section", "admission", "moved", "empty subtask reply", "empty section reply"} {
		t.Run(kind, func(t *testing.T) {
			f := newAPIFixture(t)
			s, c := statusSession(t, f)
			desired := "closed"
			admit := admitAll
			closed := func() { f.row.Checked, f.row.CompletedAt = true, new(f.row.UpdatedAt); desired = "open" }
			switch kind {
			case "recurring":
				f.row.Recurring = true
			case "child cascade":
				f.child = true
			case "ancestor cascade":
				closed()
				f.row.ParentID = "parent123"
			case "archived section":
				closed()
				f.row.SectionID = "section123"
				f.sectionArchived = true
			case "admission":
				admit = func() error { return errors.New("intent changed") }
			case "moved":
				f.row.ProjectID = "foreign"
			case "empty subtask reply":
				f.child = true
				f.empty = map[string]bool{"/api/v1/tasks": true}
			case "empty section reply":
				closed()
				f.row.SectionID = "section123"
				f.empty = map[string]bool{"/api/v1/sections/section123": true}
			}
			_, err := s.WriteStatus(t.Context(), c, StatusTarget{ID: f.row.ID}, desired, admit)
			require.Error(t, err)
			require.Empty(t, f.posts)
		})
	}
}

// Contract: a write whose response is lost is ambiguous, and the retry reads
// Todoist first instead of sending a duplicate.
func TestStatusAmbiguousWriteRecoversWithoutDuplicate(t *testing.T) {
	f := newAPIFixture(t)
	s, c := statusSession(t, f)
	f.lost = true
	_, err := s.WriteStatus(t.Context(), c, StatusTarget{ID: f.row.ID}, "closed", admitAll)
	statusErr, ok := errors.AsType[*issuesync.StatusError](err)
	require.True(t, ok)
	require.True(t, statusErr.Ambiguous)
	require.Len(t, f.posts, 1)
	got, err := s.WriteStatus(t.Context(), c, StatusTarget{ID: f.row.ID}, "closed", admitAll)
	require.NoError(t, err)
	require.Equal(t, "closed", got.Status)
	require.Len(t, f.posts, 1)
}

// Contract: a write that cannot be verified afterwards stays ambiguous.
func TestStatusWrongVerificationKeepsAmbiguousIntent(t *testing.T) {
	f := newAPIFixture(t)
	s, c := statusSession(t, f)
	f.wrong = true
	_, err := s.WriteStatus(t.Context(), c, StatusTarget{ID: f.row.ID}, "closed", admitAll)
	statusErr, ok := errors.AsType[*issuesync.StatusError](err)
	require.True(t, ok)
	require.True(t, statusErr.Ambiguous)
	require.Len(t, f.posts, 1)
}

// Contract: a task last seen closed may have been edited after completion, so
// a reopen searches its history from the floor and still finds the task.
func TestStatusReopenFindsTaskEditedAfterCompletion(t *testing.T) {
	f := newAPIFixture(t)
	s, c := statusSession(t, f)
	completed := f.row.UpdatedAt.Add(time.Hour)
	f.row.Checked, f.row.CompletedAt = true, new(completed)
	f.row.UpdatedAt = completed.Add(time.Hour)
	closed := "closed"
	prior := &db.IssueStatusObservation{Raw: &closed, Version: f.row.UpdatedAt}
	got, err := s.WriteStatus(t.Context(), c, StatusTarget{ID: f.row.ID, Prior: prior}, "open", admitAll)
	require.NoError(t, err)
	require.Equal(t, "open", got.Status)
	require.Len(t, f.posts, 1)
}

// Contract: a task Todoist returns deleted or in another project is out of
// scope. Kata reports it as blocked instead of reusing an earlier closed result.
func TestStatusOutOfScopeTaskIsBlockedNotClosed(t *testing.T) {
	for _, kind := range []string{"moved", "deleted"} {
		t.Run(kind, func(t *testing.T) {
			f := newAPIFixture(t)
			s, c := statusSession(t, f)
			if kind == "moved" {
				f.row.ProjectID = "foreign"
			} else {
				f.row.Deleted = true
			}
			closed := "closed"
			prior := &db.IssueStatusObservation{Raw: &closed, Version: f.row.UpdatedAt}
			_, err := s.ReadStatus(t.Context(), c, StatusTarget{ID: f.row.ID, Prior: prior})
			statusErr, ok := errors.AsType[*issuesync.StatusError](err)
			require.True(t, ok, "got %v", err)
			require.True(t, statusErr.Blocked)
		})
	}
}

// Contract: a task that reopens while Kata reads completion history is open.
func TestStatusReopenDuringHistoryReadWins(t *testing.T) {
	f := newAPIFixture(t)
	f.row.Checked, f.row.CompletedAt = true, new(f.row.UpdatedAt)
	f.reopenOnHistory = true
	s, c := statusSession(t, f)
	got, err := s.ReadStatus(t.Context(), c, StatusTarget{ID: f.row.ID})
	require.NoError(t, err)
	require.Equal(t, "open", got.Status)
}

// Versioned reads must retain the provider's clock so the store can reject
// a stale reversal instead of inventing a newer observation.
func TestStatusReadRetainsOlderProviderVersion(t *testing.T) {
	for _, completed := range []bool{false, true} {
		t.Run(map[bool]string{false: "active", true: "completion"}[completed], func(t *testing.T) {
			f := newAPIFixture(t)
			if completed {
				f.row.Checked = true
				f.row.CompletedAt = new(f.row.UpdatedAt)
			}
			s, c := statusSession(t, f)
			priorRaw := "closed"
			prior := &db.IssueStatusObservation{Raw: &priorRaw, Version: f.row.UpdatedAt.Add(time.Hour)}
			got, err := s.ReadStatus(t.Context(), c, StatusTarget{ID: f.row.ID, Prior: prior})
			require.NoError(t, err)
			require.True(t, got.Version.Equal(f.row.UpdatedAt.Truncate(time.Millisecond)))
		})
	}
}

// Multiple missing linked tasks share the bounded history scan within a run.
func TestStatusMultipleCompletionsShareHistory(t *testing.T) {
	t.Run("read", func(t *testing.T) {
		f := &apiFixture{t: t}
		completed := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
		rows := []Task{testTask(), testTask()}
		for i := range rows {
			rows[i].ID = []string{"first", "second"}[i]
			rows[i].Checked = true
			rows[i].CompletedAt = &completed
			rows[i].UpdatedAt = completed
		}
		var historyReads int
		f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/api/v1/user" {
				if err := json.MarshalWrite(w, map[string]any{"id": testConfig().AccountID, "email": "person@example.com"}); err != nil {
					t.Errorf("write response: %v", err)
					return
				}
				return
			}
			if strings.HasPrefix(r.URL.Path, "/api/v1/tasks/") && r.URL.Path != "/api/v1/tasks/completed/by_completion_date" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if r.URL.Path != "/api/v1/tasks/completed/by_completion_date" {
				t.Errorf("unexpected request: %s", r.URL.Path)
				w.WriteHeader(http.StatusNotFound)
				return
			}
			historyReads++
			since, _ := time.Parse(time.RFC3339Nano, r.URL.Query().Get("since"))
			until, _ := time.Parse(time.RFC3339Nano, r.URL.Query().Get("until"))
			items := []any{}
			if !completed.Before(since) && completed.Before(until) {
				for _, row := range rows {
					items = append(items, taskJSON(row))
				}
			}
			if err := json.MarshalWrite(w, map[string]any{"items": items}); err != nil {
				t.Errorf("write response: %v", err)
				return
			}
		}))
		t.Cleanup(f.server.Close)
		c := f.cfg()
		c.HistorySince = time.Now().UTC().AddDate(-1, 0, 0).Format(time.RFC3339)
		s, err := f.client().ForRun(t.Context(), c)
		require.NoError(t, err)
		reader := s.(StatusSession)
		for i, id := range []string{"first", "second"} {
			before := historyReads
			got, err := reader.ReadStatus(t.Context(), c, StatusTarget{ID: id})
			require.NoError(t, err)
			require.Equal(t, "closed", got.Status)
			if i == 1 {
				require.Equal(t, before, historyReads, "second read must reuse history")
			}
		}
		require.LessOrEqual(t, historyReads, 5, "completion history is scanned once per session")

	})
	t.Run("write", func(t *testing.T) {
		f := &apiFixture{t: t}
		rows := map[string]Task{}
		for _, id := range []string{"first", "second"} {
			row := testTask()
			row.ID = id
			rows[id] = row
		}
		historyReads := 0
		f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.URL.Path == "/api/v1/user":
				if err := json.MarshalWrite(w, map[string]any{"id": testConfig().AccountID}); err != nil {
					t.Errorf("write response: %v", err)
					return
				}
			case r.URL.Path == "/api/v1/tasks":
				if err := json.MarshalWrite(w, map[string]any{"results": []any{}, "next_cursor": nil}); err != nil {
					t.Errorf("write response: %v", err)
					return
				}
			case r.URL.Path == "/api/v1/tasks/completed/by_completion_date":
				historyReads++
				since, _ := time.Parse(time.RFC3339Nano, r.URL.Query().Get("since"))
				until, _ := time.Parse(time.RFC3339Nano, r.URL.Query().Get("until"))
				items := []any{}
				for _, row := range rows {
					if row.Checked && !row.CompletedAt.Before(since) && row.CompletedAt.Before(until) {
						items = append(items, taskJSON(row))
					}
				}
				if err := json.MarshalWrite(w, map[string]any{"items": items}); err != nil {
					t.Errorf("write response: %v", err)
					return
				}
			case strings.HasSuffix(r.URL.Path, "/close"):
				id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/tasks/"), "/close")
				row := rows[id]
				now := time.Now().UTC().Add(-time.Second)
				row.Checked = true
				row.CompletedAt = &now
				row.UpdatedAt = now
				rows[id] = row
				_, _ = w.Write([]byte("{}"))
			default:
				id := strings.TrimPrefix(r.URL.Path, "/api/v1/tasks/")
				row, ok := rows[id]
				if !ok || row.Checked {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				if err := json.MarshalWrite(w, taskJSON(row)); err != nil {
					t.Errorf("write response: %v", err)
					return
				}
			}
		}))
		t.Cleanup(f.server.Close)
		c := f.cfg()
		c.HistorySince = time.Now().UTC().AddDate(-1, 0, 0).Format(time.RFC3339)
		session, err := f.client().ForRun(t.Context(), c)
		require.NoError(t, err)
		for i, id := range []string{"first", "second"} {
			before := historyReads
			got, err := session.(StatusSession).WriteStatus(t.Context(), c, StatusTarget{ID: id}, "closed", admitAll)
			require.NoError(t, err)
			require.Equal(t, "closed", got.Status)
			if i == 1 {
				require.Equal(t, before+1, historyReads, "verification must refresh the recent window only")
			}
		}
		require.LessOrEqual(t, historyReads, 5, "one history scan should serve both writes")

	})
}

// A recently completed linked task needs only its recent history window.
func TestStatusRecentCompletionUsesPriorWindow(t *testing.T) {
	for _, tc := range []struct {
		name        string
		priorOffset time.Duration
		wantFloor   bool
	}{{"recent", -time.Hour, false}, {"older-than-prior", time.Hour, true}} {
		t.Run(tc.name, func(t *testing.T) {
			f := &apiFixture{t: t}
			completed := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
			row := testTask()
			row.Checked, row.CompletedAt, row.UpdatedAt = true, &completed, completed
			reads := 0
			var earliest time.Time
			f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v1/user":
					if err := json.MarshalWrite(w, map[string]any{"id": testConfig().AccountID}); err != nil {
						t.Errorf("write response: %v", err)
						return
					}
				case "/api/v1/tasks/completed/by_completion_date":
					reads++
					since, _ := time.Parse(time.RFC3339Nano, r.URL.Query().Get("since"))
					until, _ := time.Parse(time.RFC3339Nano, r.URL.Query().Get("until"))
					if earliest.IsZero() || since.Before(earliest) {
						earliest = since
					}
					items := []any{}
					if !completed.Before(since) && completed.Before(until) {
						items = append(items, taskJSON(row))
					}
					if err := json.MarshalWrite(w, map[string]any{"items": items}); err != nil {
						t.Errorf("write response: %v", err)
						return
					}
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(f.server.Close)
			c := f.cfg()
			c.HistorySince = time.Now().UTC().AddDate(-1, 0, 0).Format(time.RFC3339)
			session, err := f.client().ForRun(t.Context(), c)
			require.NoError(t, err)
			open := "open"
			got, err := session.(StatusSession).ReadStatus(t.Context(), c, StatusTarget{ID: row.ID, Prior: &db.IssueStatusObservation{Raw: &open, Version: completed.Add(tc.priorOffset)}})
			require.NoError(t, err)
			require.Equal(t, "closed", got.Status)
			if tc.wantFloor {
				require.Greater(t, reads, 1)
				require.Equal(t, c.historyFloor(), earliest)
			} else {
				require.Equal(t, 1, reads)
			}
			require.Equal(t, completed, got.Version)
			if tc.priorOffset > 0 {
				require.True(t, got.Version.Before(completed.Add(tc.priorOffset)))
			}
		})
	}
}
