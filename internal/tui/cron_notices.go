package tui

import (
	"fmt"
	"sort"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"go.kenn.io/kata/pkg/client/generated"
)

// cronNoticeState tracks only the bounded project window, independently of
// the Cron screen. A successful first read establishes a silent baseline.
type cronNoticeState struct {
	key                                 cronSeenScope
	active, baseline, out, dirty, timer bool
	retrying, offline                   bool
	epoch                               uint64
	retryDelay                          time.Duration
	observed                            map[string]generated.CronRun
	pending                             map[string]generated.CronRun
}

type cronNoticeReadMsg struct {
	key   cronSeenScope
	epoch uint64
	runs  []generated.CronRun
	err   error
}
type cronNoticeTickMsg struct {
	key   cronSeenScope
	epoch uint64
}
type cronNoticeRetryMsg struct {
	key   cronSeenScope
	epoch uint64
}

func (m Model) cronNoticeSync() (Model, tea.Cmd) {
	key := m.cronSeenKey()
	if m.scope.allProjects || key.projectID == 0 || m.api == nil {
		m.cronNotices = cronNoticeState{}
		return m, nil
	}
	if !m.cronNotices.active || m.cronNotices.key != key {
		m.cronNotices = cronNoticeState{key: key, active: true, dirty: true}
	}
	if m.sseStatus != sseConnected {
		if !m.cronNotices.offline {
			m.cronNotices.offline = true
			m.cronNotices.epoch++
			m.cronNotices.out, m.cronNotices.timer, m.cronNotices.retrying = false, false, false
			m.cronNotices.dirty = true
		}
		return m, nil
	}
	m.cronNotices.offline = false
	if m.cronSeen == nil {
		m.cronSeen = newCronSeenManager()
	}
	uid := m.projectUIDByID[key.projectID]
	if uid == "" {
		return m, nil
	}
	load := m.cronSeen.resolve(key, uid)
	if m.cronNotices.out || m.cronNotices.retrying || !m.cronNotices.dirty {
		return m, load
	}
	m.cronNotices.out, m.cronNotices.dirty = true, false
	api, id, epoch := m.api, key.projectID, m.cronNotices.epoch
	m.cronSeen.mu.Lock()
	ready := m.cronSeen.tail
	m.cronSeen.mu.Unlock()
	return m, combineCmds(load, func() tea.Msg {
		if ready != nil {
			<-ready
		}
		page, err := cronRead(api, api.ListCronRuns, id)
		return cronNoticeReadMsg{key: key, epoch: epoch, runs: page.runs, err: err}
	})
}

func (m Model) cronNoticeRead(msg cronNoticeReadMsg) (Model, tea.Cmd) {
	s := &m.cronNotices
	if !s.active || s.key != msg.key || s.epoch != msg.epoch || s.offline || m.sseStatus != sseConnected || m.cronSeenKey() != msg.key || m.scope.allProjects {
		return m, nil
	}
	s.out = false
	if msg.err != nil {
		s.dirty, s.retrying = true, true
		if s.retryDelay == 0 {
			s.retryDelay = time.Second
		} else {
			s.retryDelay = min(s.retryDelay*2, 30*time.Second)
		}
		key, epoch, delay := s.key, s.epoch, s.retryDelay
		return m, tickAfter(delay, func(time.Time) tea.Msg { return cronNoticeRetryMsg{key: key, epoch: epoch} })
	}
	s.retryDelay = 0
	current := make(map[string]generated.CronRun, len(msg.runs))
	for _, run := range msg.runs {
		if run.UID != "" {
			current[run.UID] = run
		}
	}
	if !s.baseline {
		s.baseline, s.observed = true, current
		return m, nil
	}
	seen, _ := m.cronSeenState()
	if s.pending == nil {
		s.pending = make(map[string]generated.CronRun)
	}
	for uid, run := range current {
		old, existed := s.observed[uid]
		if cronSeenFailure(run) && !cronRunSeen(seen, run) && (!existed || !cronSeenFailure(old)) {
			s.pending[uid] = run
		}
	}
	for uid := range s.pending {
		run, ok := current[uid]
		if !ok || !cronSeenFailure(run) || cronRunSeen(seen, run) {
			delete(s.pending, uid)
		} else {
			s.pending[uid] = run
		}
	}
	s.observed = current
	if len(s.pending) == 0 || s.timer {
		return m, nil
	}
	s.timer = true
	key, epoch := s.key, s.epoch
	return m, tickAfter(500*time.Millisecond, func(time.Time) tea.Msg { return cronNoticeTickMsg{key: key, epoch: epoch} })
}

func (m Model) cronNoticeTick(msg cronNoticeTickMsg) (Model, tea.Cmd) {
	s := &m.cronNotices
	if !s.active || s.key != msg.key || s.epoch != msg.epoch || s.offline || m.sseStatus != sseConnected || m.cronSeenKey() != msg.key || m.scope.allProjects {
		return m, nil
	}
	s.timer = false
	if s.out || s.dirty {
		s.timer = true
		key, epoch := s.key, s.epoch
		return m, tickAfter(500*time.Millisecond, func(time.Time) tea.Msg { return cronNoticeTickMsg{key: key, epoch: epoch} })
	}
	seen, _ := m.cronSeenState()
	groups := map[string]int{}
	for _, run := range s.pending {
		if cronRunSeen(seen, run) {
			continue
		}
		name := ""
		for _, p := range []*string{run.JobName, run.WorkflowName, run.JobUID, run.WorkflowUID} {
			if p != nil && *p != "" {
				name = *p
				break
			}
		}
		if name == "" {
			name = run.UID
		}
		groups[name]++
	}
	s.pending = nil
	if len(groups) == 0 {
		return m, nil
	}
	names := make([]string, 0, len(groups))
	for name, count := range groups {
		if count > 1 {
			name = fmt.Sprintf("%s (%d)", name, count)
		}
		names = append(names, name)
	}
	sort.Strings(names)
	return m.undoNotice("Cron failures: "+strings.Join(names, ", "), toastInfo)
}

// cronNoticeRetry releases a failed read after backoff; the normal sync path
// starts the next read and coalesces any events received during the wait.
func (m Model) cronNoticeRetry(msg cronNoticeRetryMsg) Model {
	s := &m.cronNotices
	if s.active && s.key == msg.key && s.epoch == msg.epoch && !s.offline && m.sseStatus == sseConnected && m.cronSeenKey() == msg.key && !m.scope.allProjects {
		s.retrying = false
	}
	return m
}
