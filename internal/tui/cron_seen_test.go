package tui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/gofrs/flock"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/pkg/client/generated"
)

type cronSeenInstanceAPI struct {
	KataAPI
	instance string
}

func TestCronSeenSessionStateSurvivesReturningToProject(t *testing.T) {
	m := newCronSeenManager()
	origin := cronSeenScope{conn: 1, scope: 1, projectID: 7}
	returned := cronSeenScope{conn: 1, scope: 3, projectID: 7}
	remote := cronSeenScope{conn: 2, scope: 4, projectID: 42}
	unrelated := cronSeenScope{conn: 2, scope: 5, projectID: 7}
	m.entries[origin] = &cronSeenEntry{uid: "project-a", seen: cronSeenProject{Runs: []string{"run-a"}}, err: errors.New("write failed")}
	m.entries[returned] = &cronSeenEntry{uid: "project-a"}
	m.entries[remote] = &cronSeenEntry{uid: "project-a"}
	m.entries[unrelated] = &cronSeenEntry{uid: "project-b"}
	for _, key := range []cronSeenScope{returned, remote} {
		seen, warning := m.snapshot(key)
		require.Contains(t, seen.Runs, "run-a")
		require.NotEmpty(t, warning)
	}
	seen, _ := m.snapshot(unrelated)
	require.NotContains(t, seen.Runs, "run-a")
}

func TestCronSeenSessionPrunesOnlySettledEntries(t *testing.T) {
	m := newCronSeenManager()
	for i := range cronSeenSessionLimit + 1 {
		key := cronSeenScope{conn: 1, scope: uint64(i + 1), projectID: int64(i + 1)}
		e := m.entry(key)
		e.uid = fmt.Sprintf("project-%d", i)
	}
	unresolved := cronSeenScope{conn: 2, scope: 1}
	pending := cronSeenScope{conn: 2, scope: 2}
	failed := cronSeenScope{conn: 2, scope: 3}
	inflight := cronSeenScope{conn: 2, scope: 4}
	local := cronSeenScope{conn: 2, scope: 5}
	m.entries[unresolved] = &cronSeenEntry{pending: cronSeenProject{Runs: []string{"unresolved"}}}
	m.entries[pending] = &cronSeenEntry{uid: "pending", pending: cronSeenProject{Runs: []string{"pending"}}}
	m.entries[failed] = &cronSeenEntry{uid: "failed", err: errors.New("write failed")}
	m.entries[inflight] = &cronSeenEntry{uid: "inflight", inflight: 1}
	// A successful capped union can omit a locally acknowledged UID even
	// when this scope itself contains fewer than the disk limit.
	m.entries[local] = &cronSeenEntry{uid: "local", localAck: true, seen: cronSeenProject{Runs: []string{"old-run"}}}
	m.prune()
	require.Len(t, m.entries, cronSeenSessionLimit+5)
	require.NotContains(t, m.entries, cronSeenScope{conn: 1, scope: 1, projectID: 1})
	for _, key := range []cronSeenScope{unresolved, pending, failed, inflight, local} {
		require.Contains(t, m.entries, key)
	}
}

func TestCronSeenUnresolvedOriginDoesNotMigrate(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	m := newCronSeenManager()
	origin := cronSeenScope{conn: 1, scope: 1, projectID: 7}
	next := cronSeenScope{conn: 1, scope: 2, projectID: 7}
	m.acknowledge(origin, cronSeenProject{Runs: []string{"run-a"}})
	m.resolve(next, "project-b")
	require.ErrorContains(t, m.drain(3*time.Second), "identity unavailable")
	seen, warning := m.snapshot(next)
	require.NotContains(t, seen.Runs, "run-a")
	require.Contains(t, warning, "unsaved")
	require.Contains(t, m.entries[origin].pending.Runs, "run-a")
}

func (a cronSeenInstanceAPI) GetInstance(context.Context) (InstanceInfo, error) {
	return InstanceInfo{InstanceUID: a.instance}, nil
}

func TestCronSeenWatermarkAndFallback(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 123, time.UTC)
	ended := at.Add(time.Nanosecond)
	runs := []generated.CronRun{
		{UID: "ended", Status: "failed", EndedAt: &ended, UpdatedAt: at.Add(time.Hour)},
		{UID: "fallback", Status: "unknown", UpdatedAt: at},
		{UID: "untimed", Status: "failed"},
		{UID: "success", Status: "succeeded", UpdatedAt: at.Add(time.Hour)},
	}
	state := cronSeenClear(runs)
	require.Equal(t, ended, *state.ClearedThrough)
	require.Equal(t, []string{"untimed"}, state.Runs)
	require.True(t, cronRunSeen(state, runs[0]))
	require.True(t, cronRunSeen(state, runs[1]))
	require.True(t, cronRunSeen(state, runs[2]))
	require.True(t, cronRunSeen(state, generated.CronRun{UID: "late", UpdatedAt: ended}))
	require.False(t, cronRunSeen(state, generated.CronRun{UID: "new", UpdatedAt: ended.Add(time.Nanosecond)}))
	require.False(t, cronRunSeen(state, generated.CronRun{UID: "no-time"}))
}

func TestCronSeenMergeKeepsSessionUIDsAndMaximum(t *testing.T) {
	before := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	after := before.Add(time.Second)
	runs := make([]string, 1001)
	for i := range runs {
		runs[i] = fmt.Sprintf("%04d", i)
	}
	state := mergeCronSeen(cronSeenProject{Runs: runs, ClearedThrough: &after}, cronSeenProject{Runs: []string{"1000"}, ClearedThrough: &before})
	require.Len(t, state.Runs, cronSeenLimit+1)
	require.Equal(t, "0000", state.Runs[0])
	require.Equal(t, after, *state.ClearedThrough)
}

func TestCronSeenOlderAcknowledgementSurvivesSessionCap(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	const projectUID = "project-a"
	runs := make([]string, cronSeenLimit)
	for i := range runs {
		runs[i] = fmt.Sprintf("Z%04d", i)
	}
	require.NoError(t, writeCronSeen(t.Context(), projectUID, cronSeenProject{Runs: runs}))
	m := cronFixture(t)
	m.projectUIDByID = map[int64]string{7: projectUID}
	data := *m.cron.data
	data.runs = slices.Clone(data.runs)
	data.runs[0].Status = "failed"
	m = m.cronLoaded(cronLoadedMsg(data))
	m.cronSeen.resolve(m.cronSeenKey(), projectUID)
	require.NoError(t, m.cronSeen.drain(3*time.Second))
	m = sendRune(m, '3')
	require.Contains(t, stripANSI(renderCron(m)), "1 unseen")
	m = sendKey(m, tea.KeyEnter)
	state, _ := m.cronSeenState()
	require.True(t, cronRunSeen(state, data.runs[0]))
	require.NoError(t, m.cronSeen.drain(3*time.Second))
	state, _ = m.cronSeenState()
	require.True(t, cronRunSeen(state, data.runs[0]))
	file, err := readCronSeenFile(filepath.Join(home, "tui", "cron-seen.json"))
	require.NoError(t, err)
	require.Len(t, file.Projects[projectUID].Runs, cronSeenLimit)
	require.NotContains(t, file.Projects[projectUID].Runs, data.runs[0].UID)
	// A different writer can fill the disk union so this successful write
	// leaves the acknowledgement only in the session. Cache pressure must
	// not discard it merely because this entry is settled.
	m.cronSeen.mu.Lock()
	for i := 0; i <= cronSeenSessionLimit; i++ {
		e := m.cronSeen.entry(cronSeenScope{conn: 99, scope: uint64(i + 1)})
		e.uid = fmt.Sprintf("other-%d", i)
	}
	m.cronSeen.prune()
	m.cronSeen.mu.Unlock()
	state, _ = m.cronSeenState()
	require.True(t, cronRunSeen(state, data.runs[0]))
	restarted := newCronSeenManager()
	restarted.resolve(m.cronSeenKey(), projectUID)
	require.NoError(t, restarted.drain(3*time.Second))
	restartedState, _ := restarted.snapshot(m.cronSeenKey())
	require.False(t, cronRunSeen(restartedState, data.runs[0]))
}

// Opening a failed run acknowledges it across TUI restarts for the same project.
func TestCronSeenOpenFailureSurvivesRestart(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	const projectUID = "01ARZ3NDEKTSV4RRFFQ69G5FB9"
	fixture := func() Model {
		m := cronFixture(t)
		m.projectUIDByID = map[int64]string{7: projectUID}
		data := *m.cron.data
		data.runs[0].Status = "failed"
		m = m.cronLoaded(cronLoadedMsg(data))
		return sendRune(m, '3')
	}

	m := fixture()
	require.Contains(t, stripANSI(renderCron(m)), "1 unseen")
	m, cmd := pressEnter(m)
	m = deliverCron(m, cmd)
	// Ordinary quit must drain accepted acknowledgements before it returns.
	m, _ = updateModel(m, tea.KeyPressMsg{Code: 'q', Text: "q"})
	_, cmd = updateModel(m, tea.KeyPressMsg{Code: 'y', Text: "y"})
	runCmdTree(cmd)

	restarted := fixture()
	require.NoError(t, restarted.cronSeen.drain(3*time.Second))
	require.Contains(t, stripANSI(renderCron(restarted)), "0 unseen")
}

func TestCronSeenConcurrentMergeAndModes(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t1 := time.Date(2026, 1, 1, 0, 0, 0, 1, time.UTC)
	t2 := t1.Add(time.Nanosecond)
	errch := make(chan error, 3)
	for _, item := range []struct {
		uid, run string
		at       time.Time
	}{
		{"project-a", "run-a", t1}, {"project-a", "run-b", t2}, {"project-b", "run-c", t1},
	} {
		go func() {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			errch <- writeCronSeen(ctx, item.uid, cronSeenProject{Runs: []string{item.run}, ClearedThrough: &item.at})
		}()
	}
	for range 3 {
		require.NoError(t, <-errch)
	}
	path := filepath.Join(home, "tui", "cron-seen.json")
	state, err := readCronSeenFile(path)
	require.NoError(t, err)
	require.Equal(t, []string{"run-a", "run-b"}, state.Projects["project-a"].Runs)
	require.Equal(t, t2, *state.Projects["project-a"].ClearedThrough)
	require.Equal(t, []string{"run-c"}, state.Projects["project-b"].Runs)
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	info, err = os.Stat(filepath.Dir(path))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o700), info.Mode().Perm())
}

func TestCronSeenInvalidStateIsNotReplaced(t *testing.T) {
	for name, content := range map[string]string{"corrupt": "{", "unsupported": `{"version":2,"projects":{}}`, "invalid": `{"version":1,"projects":{"":{"runs":[]}}}`} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("KATA_HOME", home)
			dir := filepath.Join(home, "tui")
			require.NoError(t, os.MkdirAll(dir, 0o700))
			path := filepath.Join(dir, "cron-seen.json")
			require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
			manager := newCronSeenManager()
			key := cronSeenScope{conn: 1, scope: 1, projectID: 7}
			manager.resolve(key, "project-a")
			require.NoError(t, manager.drain(3*time.Second))
			_, warning := manager.snapshot(key)
			require.Contains(t, warning, "not saved")
			manager.acknowledge(key, cronSeenProject{Runs: []string{"run-a"}})
			require.Error(t, manager.drain(3*time.Second))
			state, message := manager.snapshot(key)
			require.Contains(t, state.Runs, "run-a")
			require.Contains(t, message, "not saved")
			actual, err := os.ReadFile(path) //nolint:gosec // The path is inside the synthetic test home.
			require.NoError(t, err)
			require.Equal(t, content, string(actual))
		})
	}
}

func TestCronSeenUnreadableDisablesSessionWrites(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	path := filepath.Join(home, "tui", "cron-seen.json")
	require.NoError(t, os.MkdirAll(path, 0o700))
	manager := newCronSeenManager()
	first := cronSeenScope{conn: 1, scope: 1, projectID: 7}
	manager.resolve(first, "project-a")
	require.NoError(t, manager.drain(3*time.Second))
	_, warning := manager.snapshot(first)
	require.Contains(t, warning, "not saved")
	require.NoError(t, os.Remove(path))
	second := cronSeenScope{conn: 1, scope: 2, projectID: 8}
	manager.resolve(second, "project-b")
	manager.acknowledge(second, cronSeenProject{Runs: []string{"run-b"}})
	require.Error(t, manager.drain(3*time.Second))
	_, err := os.Stat(path)
	require.ErrorIs(t, err, os.ErrNotExist)
	state, message := manager.snapshot(second)
	require.Contains(t, state.Runs, "run-b")
	require.Contains(t, message, "not saved")
}

func TestCronSeenIdentityArrivesAfterFailure(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	m := cronFixture(t)
	m.api = cronSeenInstanceAPI{KataAPI: m.api, instance: "daemon-a"}
	data := *m.cron.data
	data.runs = slices.Clone(data.runs)
	data.runs[0].Status = "failed"
	m = m.cronLoaded(cronLoadedMsg(data))
	m = sendRune(m, '3')
	m = sendKey(m, tea.KeyEnter)
	state, message := m.cronSeenState()
	require.Contains(t, message, "identity unavailable")
	require.True(t, cronRunSeen(state, data.runs[0]))
	// A failed lookup does not discard the pending acknowledgement.
	m, _ = updateModel(m, projectsLoadedMsg{connGen: m.connGen, gen: m.projectsGen, err: errors.New("offline")})
	state, _ = m.cronSeenState()
	require.True(t, cronRunSeen(state, data.runs[0]))
	m, _ = updateModel(m, projectsLoadedMsg{connGen: m.connGen, gen: m.projectsGen, uids: map[int64]string{7: "project-a"}})
	require.NoError(t, m.cronSeen.drain(3*time.Second))
	home, err := config.KataHome()
	require.NoError(t, err)
	file, err := readCronSeenFile(filepath.Join(home, "tui", "cron-seen.json"))
	require.NoError(t, err)
	require.Contains(t, file.Projects["project-a"].Runs, data.runs[0].UID)
}

func TestCronSeenReturningToScopeDoesNotInferOriginalIdentity(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	m := cronFixture(t)
	m.api = cronSeenInstanceAPI{KataAPI: m.api, instance: "daemon-a"}
	data := *m.cron.data
	data.runs = slices.Clone(data.runs)
	data.runs[0].Status = "failed"
	m = m.cronLoaded(cronLoadedMsg(data))
	m = sendRune(m, '3')
	m = sendKey(m, tea.KeyEnter)
	require.ErrorContains(t, m.cronSeen.drain(3*time.Second), "identity unavailable")
	m.projectsCursor = 0
	m, _ = m.applyProjectsViewSelection([]projectsRow{{projectID: 8, name: "other"}})
	m.projectsCursor = 0
	m, _ = m.applyProjectsViewSelection([]projectsRow{{projectID: 7, name: "original"}})
	m.projectUIDByID = map[int64]string{7: "project-a"}
	m.view = viewCron
	m, _ = m.cronSync()
	require.ErrorContains(t, m.cronSeen.drain(3*time.Second), "identity unavailable")
	state, message := m.cronSeenState()
	require.Contains(t, message, "unsaved")
	require.False(t, cronRunSeen(state, data.runs[0]))
	file, err := readCronSeenFile(filepath.Join(home, "tui", "cron-seen.json"))
	require.NoError(t, err)
	require.NotContains(t, file.Projects["project-a"].Runs, data.runs[0].UID)
}

func TestCronSeenReturningDaemonRequiresMatchingInstance(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	m := cronFixture(t)
	m.api = cronSeenInstanceAPI{KataAPI: m.api, instance: "daemon-a"}
	data := *m.cron.data
	data.runs = slices.Clone(data.runs)
	data.runs[0].Status = "failed"
	m = m.cronLoaded(cronLoadedMsg(data))
	m = sendRune(m, '3')
	m = sendKey(m, tea.KeyEnter)
	require.ErrorContains(t, m.cronSeen.drain(3*time.Second), "identity unavailable")
	// A different daemon with the same numeric project ID must not inherit it.
	m.connGen++
	m.scopeGen++
	m.api = cronSeenInstanceAPI{KataAPI: m.api, instance: "daemon-b"}
	m.projectUIDByID = map[int64]string{7: "project-b"}
	m, _ = m.cronSync()
	require.ErrorContains(t, m.cronSeen.drain(3*time.Second), "identity unavailable")
	state, _ := m.cronSeenState()
	require.False(t, cronRunSeen(state, data.runs[0]))
	// A later scope cannot prove the origin of the stranded entry.
	m.connGen++
	m.scopeGen++
	m.api = cronSeenInstanceAPI{KataAPI: m.api, instance: "daemon-a"}
	m.projectUIDByID = map[int64]string{7: "project-a"}
	m, _ = m.cronSync()
	require.ErrorContains(t, m.cronSeen.drain(3*time.Second), "identity unavailable")
	state, _ = m.cronSeenState()
	require.False(t, cronRunSeen(state, data.runs[0]))
	file, err := readCronSeenFile(filepath.Join(home, "tui", "cron-seen.json"))
	require.NoError(t, err)
	require.NotContains(t, file.Projects["project-a"].Runs, data.runs[0].UID)
	require.NotContains(t, file.Projects["project-b"].Runs, data.runs[0].UID)
}

func TestCronSeenMissingOriginInstanceStaysUnsaved(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	m := cronFixture(t)
	m.api = cronSeenInstanceAPI{KataAPI: m.api}
	data := *m.cron.data
	data.runs = slices.Clone(data.runs)
	data.runs[0].Status = "failed"
	m = m.cronLoaded(cronLoadedMsg(data))
	m = sendRune(m, '3')
	m = sendKey(m, tea.KeyEnter)
	require.ErrorContains(t, m.cronSeen.drain(3*time.Second), "identity unavailable")
	m.connGen++
	m.scopeGen++
	m.api = cronSeenInstanceAPI{KataAPI: m.api, instance: "daemon-a"}
	m.projectUIDByID = map[int64]string{7: "project-a"}
	m, _ = m.cronSync()
	require.ErrorContains(t, m.cronSeen.drain(3*time.Second), "identity unavailable")
	state, message := m.cronSeenState()
	require.False(t, cronRunSeen(state, data.runs[0]))
	require.Contains(t, message, "another scope are unsaved")
}

func TestCronSeenTransientWriteFailureRetriesAcrossScopes(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	manager := newCronSeenManager()
	first := cronSeenScope{conn: 1, scope: 1, projectID: 7}
	second := cronSeenScope{conn: 1, scope: 2, projectID: 8}
	manager.resolve(first, "project-a")
	require.NoError(t, manager.drain(3*time.Second))
	obstruction := filepath.Join(home, "tui")
	require.NoError(t, os.WriteFile(obstruction, []byte("temporary obstruction"), 0o600))
	manager.acknowledge(first, cronSeenProject{Runs: []string{"run-a"}})
	require.Error(t, manager.drain(3*time.Second))
	require.NoError(t, os.Remove(obstruction))
	manager.resolve(second, "project-b")
	manager.acknowledge(second, cronSeenProject{Runs: []string{"run-b"}})
	require.NoError(t, manager.drain(3*time.Second))
	_, message := manager.snapshot(first)
	require.Empty(t, message)
	file, err := readCronSeenFile(filepath.Join(home, "tui", "cron-seen.json"))
	require.NoError(t, err)
	require.Contains(t, file.Projects["project-a"].Runs, "run-a")
	require.Contains(t, file.Projects["project-b"].Runs, "run-b")
}

func TestCronSeenReadFailureDuringWriteDisablesRetries(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	manager := newCronSeenManager()
	first := cronSeenScope{conn: 1, scope: 1, projectID: 7}
	second := cronSeenScope{conn: 1, scope: 2, projectID: 8}
	manager.resolve(first, "project-a")
	require.NoError(t, manager.drain(3*time.Second))
	dir := filepath.Join(home, "tui")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	path := filepath.Join(dir, "cron-seen.json")
	require.NoError(t, os.WriteFile(path, []byte("invalid"), 0o600))
	manager.acknowledge(first, cronSeenProject{Runs: []string{"run-a"}})
	require.Error(t, manager.drain(3*time.Second))
	manager.resolve(second, "project-b")
	manager.acknowledge(second, cronSeenProject{Runs: []string{"run-b"}})
	require.Error(t, manager.drain(3*time.Second))
	data, err := os.ReadFile(path) //nolint:gosec // The path is inside the synthetic test home.
	require.NoError(t, err)
	require.Equal(t, "invalid", string(data))
}

func TestCronSeenDelayedIdentityAndScopeIsolation(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	manager := newCronSeenManager()
	origin := cronSeenScope{conn: 1, scope: 1, projectID: 7}
	other := cronSeenScope{conn: 2, scope: 2, projectID: 7}
	manager.resolve(origin, "")
	manager.acknowledge(origin, cronSeenProject{Runs: []string{"run-a"}})
	require.ErrorContains(t, manager.drain(time.Second), "identity unavailable")
	manager.resolve(other, "project-b")
	require.ErrorContains(t, manager.drain(3*time.Second), "identity unavailable")
	state, _ := manager.snapshot(other)
	require.NotContains(t, state.Runs, "run-a")
	manager.resolve(origin, "project-a")
	require.NoError(t, manager.drain(3*time.Second))
	home, err := config.KataHome()
	require.NoError(t, err)
	file, err := readCronSeenFile(filepath.Join(home, "tui", "cron-seen.json"))
	require.NoError(t, err)
	require.Equal(t, []string{"run-a"}, file.Projects["project-a"].Runs)
	require.NotContains(t, file.Projects["project-b"].Runs, "run-a")
}

func TestCronSeenDaemonSwitchUsesProjectUID(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	manager := newCronSeenManager()
	first := cronSeenScope{conn: 1, scope: 1, projectID: 7}
	second := cronSeenScope{conn: 2, scope: 2, projectID: 42}
	manager.resolve(first, "project-a")
	manager.acknowledge(first, cronSeenProject{Runs: []string{"run-a"}})
	manager.resolve(second, "project-a")
	require.NoError(t, manager.drain(3*time.Second))
	state, message := manager.snapshot(second)
	require.Empty(t, message)
	require.Contains(t, state.Runs, "run-a")
}

func TestCronSeenSearchCapturesControlKeys(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	m := cronFixture(t)
	m = sendRune(m, '3')
	m = sendRune(m, '/')
	m = sendRune(m, 'u')
	m = sendRune(m, 'U')
	require.Equal(t, "uU", m.cron.lists[cronRuns].query)
	require.False(t, m.cron.unseenOnly)
}

func TestCronSeenOrphanVisibleInAllProjects(t *testing.T) {
	manager := newCronSeenManager()
	key := cronSeenScope{conn: 1, scope: 1, projectID: 7}
	manager.acknowledge(key, cronSeenProject{Runs: []string{"run-a"}})
	m := initialModel(Options{})
	m.cronSeen = manager
	m.view = viewCron
	m.cron.tab = cronRuns
	m.width, m.height = 100, 20
	m.scope.allProjects = true
	m.connGen, m.scopeGen = 2, 2
	require.Contains(t, stripANSI(renderCron(m)), "another scope are unsaved")
}

func TestCronSeenAllProjectsDoesNotWarnWithoutUnsavedState(t *testing.T) {
	m := initialModel(Options{})
	m.cronSeen = newCronSeenManager()
	m.view = viewCron
	m.width, m.height = 100, 20
	m.scope.allProjects = true
	require.NotContains(t, stripANSI(renderCron(m)), "Cron seen state not persisted")
	require.NotContains(t, stripANSI(renderCron(m)), "unsaved")
}

func TestCronSeenQuitWaitsForAcceptedWrite(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	dir := filepath.Join(home, "tui")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	lock := flock.New(filepath.Join(dir, "cron-seen.json.lock"))
	require.NoError(t, lock.Lock())
	t.Cleanup(func() { _ = lock.Unlock() })
	manager := newCronSeenManager()
	key := cronSeenScope{conn: 1, scope: 1, projectID: 7}
	manager.resolve(key, "project-a")
	manager.acknowledge(key, cronSeenProject{Runs: []string{"run-a"}})
	finished := make(chan tea.Msg, 1)
	m := initialModel(Options{})
	m.cronSeen = manager
	quit := m.quitCmd()
	go func() { finished <- quit() }()
	select {
	case msg := <-finished:
		t.Fatalf("quit returned while lock held: %v", msg)
	case <-time.After(50 * time.Millisecond): //nolint:kennlint // deadlinetest: the real file lock must hold the writer past this interval.
	}
	require.NoError(t, lock.Unlock())
	require.IsType(t, tea.QuitMsg{}, <-finished)
	require.NoError(t, manager.shutdown())
	file, err := readCronSeenFile(filepath.Join(dir, "cron-seen.json"))
	require.NoError(t, err)
	require.Equal(t, []string{"run-a"}, file.Projects["project-a"].Runs)
}

func TestCronSeenFilterAndClearIgnoreSearch(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	m := cronFixture(t)
	m.projectUIDByID = map[int64]string{7: "project-a"}
	data := *m.cron.data
	data.runs = append([]generated.CronRun(nil), data.runs...)
	data.runs[0].Status = "failed"
	data.runs = append(data.runs, generated.CronRun{UID: "other", Status: "unknown", UpdatedAt: data.runs[0].UpdatedAt.Add(time.Second)})
	m = m.cronLoaded(cronLoadedMsg(data))
	m = sendRune(m, '3')
	m = sendRune(m, 'u')
	require.Contains(t, stripANSI(renderCron(m)), "2 unseen")
	m = sendRune(m, '/')
	m = sendRune(m, 'z')
	m = sendKey(m, tea.KeyEnter)
	m = sendRune(m, 'U')
	require.NoError(t, m.cronSeen.drain(3*time.Second))
	state, _ := m.cronSeenState()
	require.True(t, cronRunSeen(state, data.runs[0]))
	require.True(t, cronRunSeen(state, data.runs[1]))
	require.Contains(t, stripANSI(renderCron(m)), "0 unseen")
	require.True(t, strings.Contains(m.cron.lists[cronRuns].query, "z"))
}

func TestCronSeenPagedHistoryAcknowledgesOlderRun(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	m := cronFixture(t)
	m.projectUIDByID = map[int64]string{7: "project-a"}
	m = sendKey(m, tea.KeyEnter)
	older := generated.CronRun{UID: "older", Status: "unknown", UpdatedAt: snapshotFixedNow}
	m = withJobHistory(m, []generated.CronRun{older})
	_, _, lines := cronScreen(m)
	i := slices.IndexFunc(lines, func(line cronLine) bool { return line.target == (cronRef{cronRuns, "older"}) })
	require.GreaterOrEqual(t, i, 0)
	for range i {
		m = sendRune(m, 'j')
	}
	m = sendKey(m, tea.KeyEnter)
	require.NoError(t, m.cronSeen.drain(3*time.Second))
	state, _ := m.cronSeenState()
	require.True(t, cronRunSeen(state, older))
	require.Len(t, m.cron.stack, 2)
	require.Equal(t, "older", m.cron.stack[1].run.UID)
}

func TestCronSeenDrainTimeoutAndUnresolvedQuit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager := newCronSeenManager()
		started, release := make(chan struct{}), make(chan struct{})
		manager.mu.Lock()
		manager.enqueue(manager.entry(cronSeenScope{conn: 1, scope: 1, projectID: 7}), func() { close(started); <-release })
		manager.mu.Unlock()
		<-started
		require.NoError(t, manager.drain(time.Millisecond))
		key := cronSeenScope{conn: 1, scope: 1, projectID: 7}
		manager.acknowledge(key, cronSeenProject{Runs: []string{"run-a"}})
		require.ErrorContains(t, manager.drain(time.Millisecond), "timed out")
		close(release)
		require.ErrorContains(t, manager.drain(time.Second), "identity unavailable")
		m := initialModel(Options{})
		m.cronSeen = manager
		require.IsType(t, tea.QuitMsg{}, m.quitCmd()())
		require.ErrorContains(t, manager.shutdown(), "identity unavailable")
	})
}
