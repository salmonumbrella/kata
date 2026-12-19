package tui

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/gofrs/flock"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/pkg/client/generated"
	"go.kenn.io/kit/atomicfile"
)

const cronSeenLimit = 1000

// Limit settled scope snapshots; unsaved and in-flight work is never evicted.
const cronSeenSessionLimit = 64

func cronSeenFailure(run generated.CronRun) bool {
	return run.Status == "failed" || run.Status == "unknown"
}

func cronSeenTime(run generated.CronRun) time.Time {
	if run.EndedAt != nil && !run.EndedAt.IsZero() {
		return *run.EndedAt
	}
	return run.UpdatedAt
}

func cronRunSeen(state cronSeenProject, run generated.CronRun) bool {
	if slices.Contains(state.Runs, run.UID) && run.UID != "" {
		return true
	}
	at := cronSeenTime(run)
	return state.ClearedThrough != nil && !at.IsZero() && !at.After(*state.ClearedThrough)
}

func cronSeenClear(runs []generated.CronRun) cronSeenProject {
	var change cronSeenProject
	for _, run := range runs {
		if !cronSeenFailure(run) {
			continue
		}
		at := cronSeenTime(run)
		if at.IsZero() {
			if run.UID != "" {
				change.Runs = append(change.Runs, run.UID)
			}
		} else if change.ClearedThrough == nil || at.After(*change.ClearedThrough) {
			change.ClearedThrough = &at
		}
	}
	return change
}

type cronSeenProject struct {
	Runs           []string   `json:"runs,omitempty"`
	ClearedThrough *time.Time `json:"cleared_through,omitempty"`
}

type cronSeenFile struct {
	Version  int                        `json:"version"`
	Projects map[string]cronSeenProject `json:"projects"`
}

// A failed read must disable writes so a bad existing file is never replaced.
type cronSeenReadError struct{ err error }

func (e cronSeenReadError) Error() string { return e.err.Error() }
func (e cronSeenReadError) Unwrap() error { return e.err }

// readCronSeenFile rejects malformed or unsupported state instead of replacing it.
func readCronSeenFile(path string) (cronSeenFile, error) {
	empty := cronSeenFile{Version: 1, Projects: map[string]cronSeenProject{}}
	data, err := os.ReadFile(path) //nolint:gosec // The path is the local Kata home seen-state file.
	if errors.Is(err, os.ErrNotExist) {
		return empty, nil
	}
	if err != nil {
		return empty, err
	}
	var state cronSeenFile
	if err := json.Unmarshal(data, &state); err != nil {
		return empty, fmt.Errorf("decode cron seen state: %w", err)
	}
	if state.Version != 1 || state.Projects == nil {
		return empty, fmt.Errorf("invalid or unsupported cron seen state version %d", state.Version)
	}
	for uid, project := range state.Projects {
		if uid == "" || slices.Contains(project.Runs, "") || (project.ClearedThrough != nil && project.ClearedThrough.IsZero()) {
			return empty, errors.New("invalid cron seen project state")
		}
	}
	return state, nil
}

func mergeCronSeen(a, b cronSeenProject) cronSeenProject {
	runs := append(slices.Clone(a.Runs), b.Runs...)
	slices.Sort(runs)
	runs = slices.Compact(runs)
	if b.ClearedThrough != nil && (a.ClearedThrough == nil || b.ClearedThrough.After(*a.ClearedThrough)) {
		a.ClearedThrough = b.ClearedThrough
	}
	a.Runs = runs
	return a
}

// writeCronSeen rereads and merges under a stable sibling lock so concurrent
// processes preserve each other's projects and acknowledgements.
func writeCronSeen(ctx context.Context, projectUID string, change cronSeenProject) error {
	if projectUID == "" {
		return errors.New("cannot save cron seen state without project UID")
	}
	home, err := config.KataHome()
	if err != nil {
		return err
	}
	dir := filepath.Join(home, "tui")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // Private directories need owner execute permission.
		return err
	}
	path := filepath.Join(dir, "cron-seen.json")
	lock := flock.New(path+".lock", flock.SetPermissions(0o600))
	locked, err := lock.TryLockContext(ctx, 10*time.Millisecond)
	if err != nil {
		return err
	}
	if !locked {
		return errors.New("cron seen lock unavailable")
	}
	defer func() { _ = lock.Unlock() }()
	state, err := readCronSeenFile(path)
	if err != nil {
		return cronSeenReadError{err}
	}
	state.Projects[projectUID] = mergeCronSeen(state.Projects[projectUID], change)
	project := state.Projects[projectUID]
	if len(project.Runs) > cronSeenLimit {
		project.Runs = project.Runs[len(project.Runs)-cronSeenLimit:]
		state.Projects[projectUID] = project
	}
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return atomicfile.WriteFile(path, data, atomicfile.WithPerm(0o600))
}

// The writer outlives Bubble Tea commands. Accepted work is chained in order,
// and quit waits on the chain independently of whether a command was delivered.
type cronSeenScope struct {
	conn, scope uint64
	projectID   int64
}

type cronSeenEntry struct {
	uid      string
	seen     cronSeenProject
	pending  cronSeenProject
	err      error
	disabled bool
	inflight int
	localAck bool
	used     uint64
}

type cronSeenManager struct {
	mu      sync.Mutex
	entries map[cronSeenScope]*cronSeenEntry
	clock   uint64
	tail    <-chan struct{}
	quitErr error
	err     error
}

type cronSeenChangedMsg struct{}

func newCronSeenManager() *cronSeenManager {
	return &cronSeenManager{entries: make(map[cronSeenScope]*cronSeenEntry)}
}

// enqueue is called with mu held. Work itself acquires mu only for snapshots
// and results, never while waiting for disk or a preceding operation.
func (s *cronSeenManager) enqueue(e *cronSeenEntry, work func()) tea.Cmd {
	e.inflight++
	previous := s.tail
	done := make(chan struct{})
	s.tail = done
	go func() {
		defer close(done)
		if previous != nil {
			<-previous
		}
		work()
		s.mu.Lock()
		e.inflight--
		s.prune()
		s.mu.Unlock()
	}()
	return func() tea.Msg { <-done; return cronSeenChangedMsg{} }
}

func (s *cronSeenManager) entry(key cronSeenScope) *cronSeenEntry {
	e := s.entries[key]
	if e == nil {
		e = &cronSeenEntry{}
		s.entries[key] = e
	}
	s.clock++
	e.used = s.clock
	return e
}

// prune is called with mu held. Dirty entries can exceed the limit: dropping
// an acknowledgement is worse than temporarily exceeding the cache budget.
// Local acknowledgements remain pinned: a capped concurrent disk merge may
// have omitted them even when the write succeeded.
func (s *cronSeenManager) prune() {
	for {
		clean := 0
		var oldest cronSeenScope
		var oldestUse uint64
		for key, e := range s.entries {
			if e.uid == "" || e.err != nil || e.disabled || e.inflight != 0 || e.localAck || len(e.pending.Runs) != 0 || e.pending.ClearedThrough != nil {
				continue
			}
			clean++
			if clean == 1 || e.used < oldestUse {
				oldest, oldestUse = key, e.used
			}
		}
		if clean <= cronSeenSessionLimit {
			return
		}
		delete(s.entries, oldest)
	}
}

func (s *cronSeenManager) resolve(key cronSeenScope, uid string) tea.Cmd {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entry(key)
	if uid == "" {
		return nil
	}
	if e.uid != "" {
		return nil
	}
	e.uid = uid
	return s.enqueue(e, func() {
		home, err := config.KataHome()
		var state cronSeenFile
		if err == nil {
			state, err = readCronSeenFile(filepath.Join(home, "tui", "cron-seen.json"))
		}
		s.mu.Lock()
		if err != nil {
			e.err, e.disabled = err, true
			s.err = err
		} else {
			e.seen = mergeCronSeen(e.seen, state.Projects[uid])
		}
		pending := e.pending
		s.mu.Unlock()
		if err == nil && (len(pending.Runs) != 0 || pending.ClearedThrough != nil) {
			s.persist(e, uid, pending)
		}
	})
}

func (s *cronSeenManager) persist(e *cronSeenEntry, uid string, change cronSeenProject) {
	if !s.persistOne(e, uid, change) {
		return
	}
	// A successful write gives previously failed scopes one retry, including
	// failures that completed after this write was queued.
	s.mu.Lock()
	var retry []struct {
		entry *cronSeenEntry
		uid   string
	}
	for _, other := range s.entries {
		if other != e && other.err != nil && other.uid != "" && !other.disabled {
			retry = append(retry, struct {
				entry *cronSeenEntry
				uid   string
			}{other, other.uid})
		}
	}
	s.mu.Unlock()
	for _, item := range retry {
		s.persistOne(item.entry, item.uid, cronSeenProject{})
	}
}

func (s *cronSeenManager) persistOne(e *cronSeenEntry, uid string, change cronSeenProject) bool {
	s.mu.Lock()
	disabled := e.disabled || s.err != nil
	change = mergeCronSeen(change, e.pending)
	s.mu.Unlock()
	if disabled {
		return false
	}
	// Accepted writes belong to the manager's lifetime, not a Bubble Tea command.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := writeCronSeen(ctx, uid, change)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		e.err = err
		if _, ok := errors.AsType[cronSeenReadError](err); ok {
			e.disabled = true
			s.err = err
		}
		return false
	}
	e.err = nil
	e.pending.Runs = slices.DeleteFunc(e.pending.Runs, func(uid string) bool { return slices.Contains(change.Runs, uid) })
	if e.pending.ClearedThrough != nil && change.ClearedThrough != nil && !e.pending.ClearedThrough.After(*change.ClearedThrough) {
		e.pending.ClearedThrough = nil
	}
	return true
}

func (s *cronSeenManager) acknowledge(key cronSeenScope, change cronSeenProject) tea.Cmd {
	if len(change.Runs) == 0 && change.ClearedThrough == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entry(key)
	e.localAck = true
	e.seen = mergeCronSeen(e.seen, change)
	e.pending = mergeCronSeen(e.pending, change)
	if e.uid == "" {
		return nil
	}
	uid := e.uid
	return s.enqueue(e, func() { s.persist(e, uid, change) })
}

func (s *cronSeenManager) snapshot(key cronSeenScope) (cronSeenProject, string) {
	if s == nil {
		return cronSeenProject{}, ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entries[key]
	if e == nil {
		e = &cronSeenEntry{}
	} else {
		s.clock++
		e.used = s.clock
	}
	// Resolved scopes for the same project share session acknowledgements even
	// when an earlier write failed or its UID was evicted from the disk cache.
	seen := e.seen
	if e.uid != "" {
		for _, other := range s.entries {
			if other != e && other.uid == e.uid {
				seen = mergeCronSeen(seen, other.seen)
			}
		}
	}
	if s.err != nil {
		return seen, "Cron seen state not saved: " + s.err.Error()
	}
	for otherKey, other := range s.entries {
		if otherKey == key {
			continue
		}
		if other.err != nil || other.uid == "" && (len(other.pending.Runs) > 0 || other.pending.ClearedThrough != nil) {
			return seen, "Cron seen acknowledgements from another scope are unsaved"
		}
	}
	if e.err != nil {
		return seen, "Cron seen state not saved: " + e.err.Error()
	}
	if e.uid == "" && (len(e.pending.Runs) != 0 || e.pending.ClearedThrough != nil) {
		return seen, "Cron seen state not persisted: project identity unavailable"
	}
	return seen, ""
}

func (s *cronSeenManager) quit() {
	err := s.drain(3 * time.Second)
	s.mu.Lock()
	s.quitErr = err
	s.mu.Unlock()
}

func (s *cronSeenManager) shutdown() error {
	s.mu.Lock()
	err := s.quitErr
	s.mu.Unlock()
	if err != nil {
		return err
	}
	return s.drain(3 * time.Second)
}

func (s *cronSeenManager) drain(timeout time.Duration) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	tail := s.tail
	s.mu.Unlock()
	if tail != nil {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		select {
		case <-tail:
		case <-timer.C:
			s.mu.Lock()
			defer s.mu.Unlock()
			for _, e := range s.entries {
				if len(e.pending.Runs) != 0 || e.pending.ClearedThrough != nil {
					return errors.New("cron seen acknowledgements may be unsaved: timed out")
				}
			}
			return nil
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.entries {
		if len(e.pending.Runs) == 0 && e.pending.ClearedThrough == nil {
			continue
		}
		if s.err != nil {
			return fmt.Errorf("cron seen acknowledgements unsaved: %w", s.err)
		}
		if e.err != nil {
			return fmt.Errorf("cron seen acknowledgements unsaved: %w", e.err)
		}
		if e.uid == "" {
			return errors.New("cron seen acknowledgements unsaved: project identity unavailable")
		}
		return errors.New("cron seen acknowledgements unsaved")
	}
	return nil
}
