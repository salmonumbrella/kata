package agentsview

import (
	"context"
	"errors"
	"math"
	"slices"
	"sync"
	"time"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/transcript"
)

// ErrTotalOverflow indicates that the total cannot fit in an int64.
var ErrTotalOverflow = errors.New("usage total cannot be represented")

// ErrDisabled indicates that no usage source is enabled.
var ErrDisabled = errors.New("usage source disabled")

// Total describes the aggregate cost and completeness of a run.
type Total struct {
	State            string `json:"state" enum:"complete,partial,unknown,no_sessions"`
	CostMicrodollars *int64 `json:"cost_microdollars,omitempty"`
	Estimated        bool   `json:"estimated"`
}

// RunSession combines a recorded session with its live usage.
type RunSession struct {
	Agent     string  `json:"agent"`
	SessionID string  `json:"session_id"`
	Step      *string `json:"step,omitempty"`
	URL       string  `json:"url,omitempty"`
	SessionUsage
}

// RunUsage contains the live usage for a recorded run.
type RunUsage struct {
	RunUID string `json:"run_uid"`
	Total
	SessionsIncomplete bool         `json:"sessions_incomplete"`
	FetchedAt          time.Time    `json:"fetched_at"`
	Sessions           []RunSession `json:"sessions"`
}

func aggregate(sessions []SessionUsage, incomplete bool) (Total, error) {
	result := Total{State: "unknown"}
	var sum int64
	seen := make(map[string]bool)
	priced, partial := false, incomplete
	for _, item := range sessions {
		if item.State != "priced" {
			partial = true
			continue
		}
		priced = true
		if seen[item.CanonicalSessionID] {
			continue
		}
		seen[item.CanonicalSessionID] = true
		if item.CostMicrodollars == nil || *item.CostMicrodollars > math.MaxInt64-sum {
			return Total{}, ErrTotalOverflow
		}
		sum += *item.CostMicrodollars
		if item.CostSource == "computed" || item.CostSource == "mixed" {
			result.Estimated = true
		}
	}
	if priced {
		result.State = "complete"
		if partial {
			result.State = "partial"
		}
		result.CostMicrodollars = &sum
	}
	return result, nil
}

// Service owns the usage client and the single doctor probe slot across
// credential reloads. Usage lookups are not queued: AgentsView sets no request
// concurrency limit, and a run records at most 64 sessions.
type Service struct {
	mu               sync.RWMutex
	cfg              config.ResolvedAgentsView
	historyBase      string
	historyFormer    []string
	current          *Client
	identity         *AttributionIdentity
	probeSlots       chan struct{}
	generation       uint64
	attributionReady bool
	renewalPending   bool
	trustPrivate     bool
	generationCtx    context.Context
	generationCancel context.CancelFunc
}

// NewService creates a usage service for the resolved configuration.
func NewService(cfg config.ResolvedAgentsView, trustPrivate bool) (*Service, error) {
	cfg.FormerURLs = slices.Clone(cfg.FormerURLs)
	s := &Service{cfg: cfg, trustPrivate: trustPrivate, attributionReady: true, probeSlots: make(chan struct{}, 1)}
	s.generationCtx, s.generationCancel = context.WithCancel(context.Background())
	if len(cfg.FormerURLs) > 0 {
		s.historyBase, _ = historyURLKey(cfg.BrowserURL)
		for _, base := range cfg.FormerURLs {
			if key, err := historyURLKey(base); err == nil {
				s.historyFormer = append(s.historyFormer, key)
			}
		}
	}
	if cfg.Enabled() {
		client, err := NewClient(cfg, trustPrivate)
		if err != nil {
			return nil, err
		}
		s.current = client
	}
	return s, nil
}

// Enabled reports whether a usage source is active.
func (s *Service) Enabled() bool { s.mu.RLock(); defer s.mu.RUnlock(); return s.current != nil }

// InvalidateIdentity synchronously fences acquisition and cancels the current
// attribution generation. A write already admitted using a snapshot before this
// call must be handled by the caller's admission/dispatch lifecycle.
func (s *Service) InvalidateIdentity() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.invalidateIdentityLocked()
}

func (s *Service) invalidateIdentityLocked() {
	s.generation++
	s.renewalPending = false
	s.identity = nil
	s.attributionReady = false
	s.generationCancel()
}

// IdentitySnapshot is a point-in-time attribution generation. Context is
// cancelled on invalidation; callers must coordinate admission and dispatch
// with reload and must not log Config, which contains credentials.
type IdentitySnapshot struct {
	Config       config.ResolvedAgentsView
	TrustPrivate bool
	Client       *Client
	Identity     AttributionIdentity
	Generation   uint64
	Context      context.Context
}

// String and GoString avoid exposing the credential in formatted snapshots.
func (IdentitySnapshot) String() string { return "agentsview.IdentitySnapshot{redacted}" }

// GoString keeps credentials out of Go-syntax formatting.
func (IdentitySnapshot) GoString() string { return "agentsview.IdentitySnapshot{redacted}" }

// IdentitySnapshot returns only a verified, currently enabled generation.
func (s *Service) IdentitySnapshot() (IdentitySnapshot, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !s.attributionReady || !s.cfg.VerifyModels || s.current == nil || s.identity == nil || s.identity.Validate() != nil {
		return IdentitySnapshot{}, false
	}
	cfg := s.cfg
	cfg.FormerURLs = slices.Clone(cfg.FormerURLs)
	return IdentitySnapshot{Config: cfg, TrustPrivate: s.trustPrivate, Client: s.current, Identity: *s.identity, Generation: s.generation, Context: s.generationCtx}, true
}

// ErrAttributionIdentityChanged means the target now identifies a different
// archive or principal. The old generation is invalidated and must be rebuilt.
var ErrAttributionIdentityChanged = errors.New("agentsview attribution identity changed")

// RenewChangedIdentity permits acquisition for a new generation only after
// RefreshIdentity fenced the supplied generation. The owner must first cancel
// and join that generation's dispatch. A concurrent invalidation or reload wins.
func (s *Service) RenewChangedIdentity(snapshot IdentitySnapshot) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.generation != snapshot.Generation+1 || !s.renewalPending || s.attributionReady || s.current != snapshot.Client || s.identity != nil || !s.cfg.VerifyModels {
		return false
	}
	s.generationCtx, s.generationCancel = context.WithCancel(context.Background())
	s.renewalPending = false
	s.attributionReady = true
	return true
}

// RefreshIdentity rechecks a published generation over a fresh bound identity
// exchange. It never publishes a new identity; a changed pair fences the old
// generation so the owner can cancel and join it before rebuilding.
func (s *Service) RefreshIdentity(ctx context.Context, snapshot IdentitySnapshot) error {
	s.mu.RLock()
	valid := s.attributionReady && s.cfg.VerifyModels && s.current != nil && s.identity != nil && s.generation == snapshot.Generation && s.current == snapshot.Client && *s.identity == snapshot.Identity
	client := s.current
	s.mu.RUnlock()
	if !valid {
		return ErrDisabled
	}
	identity, err := client.AcquireIdentity(ctx)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.attributionReady || !s.cfg.VerifyModels || s.current != client || s.generation != snapshot.Generation || s.identity == nil || *s.identity != snapshot.Identity {
		return ErrDisabled
	}
	if identity != snapshot.Identity {
		s.invalidateIdentityLocked()
		s.renewalPending = true
		return ErrAttributionIdentityChanged
	}
	return nil
}

// Reload swaps credentials only for the same targets.
// It returns false when a restart is required to change targets or enablement.
func (s *Service) Reload(cfg config.ResolvedAgentsView, trustPrivate bool) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.invalidateIdentityLocked()
	if !sameTarget(s.cfg, cfg) {
		return false, nil
	}
	if !cfg.Enabled() {
		cfg.FormerURLs = slices.Clone(cfg.FormerURLs)
		s.cfg = cfg
		s.trustPrivate = trustPrivate
		s.generationCtx, s.generationCancel = context.WithCancel(context.Background())
		s.attributionReady = true
		return true, nil
	}
	client, err := NewClient(cfg, trustPrivate)
	if err != nil {
		return false, err
	}
	cfg.FormerURLs = slices.Clone(cfg.FormerURLs)
	s.cfg = cfg
	s.current = client
	s.trustPrivate = trustPrivate
	s.generationCtx, s.generationCancel = context.WithCancel(context.Background())
	s.attributionReady = true
	return true, nil
}

// VerifiedIdentity acquires identity using the current credential and caches it
// only while that client remains current. Reload invalidates the cached value.
func (s *Service) VerifiedIdentity(ctx context.Context) (AttributionIdentity, error) {
	s.mu.RLock()
	client, enabled, cached, generation := s.current, s.cfg.VerifyModels && s.attributionReady, s.identity, s.generation
	if client == nil || !enabled {
		s.mu.RUnlock()
		return AttributionIdentity{}, ErrDisabled
	}
	if cached != nil {
		identity := *cached
		s.mu.RUnlock()
		return identity, nil
	}
	s.mu.RUnlock()
	identity, err := client.AcquireIdentity(ctx)
	if err != nil {
		return AttributionIdentity{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.current != client || !s.cfg.VerifyModels || !s.attributionReady || s.generation != generation {
		return AttributionIdentity{}, errors.New("agentsview configuration changed during identity acquisition")
	}
	if err := identity.Validate(); err != nil {
		return AttributionIdentity{}, err
	}
	s.identity = &identity
	return identity, nil
}

// Usage looks up and aggregates the recorded sessions for a run.
func (s *Service) Usage(ctx context.Context, uid string, summary cron.Summary) (RunUsage, error) {
	s.mu.RLock()
	client, cfg := s.current, s.cfg
	s.mu.RUnlock()
	if client == nil {
		return RunUsage{}, ErrDisabled
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	result := RunUsage{RunUID: uid, FetchedAt: time.Now().UTC(), Sessions: []RunSession{}}
	result.SessionsIncomplete = summary.SessionsIncomplete != nil && *summary.SessionsIncomplete
	if summary.Sessions == nil || len(*summary.Sessions) == 0 {
		result.State = "no_sessions"
		if result.SessionsIncomplete {
			result.State = "unknown"
		}
		return result, nil
	}
	entries := *summary.Sessions
	result.Sessions = make([]RunSession, len(entries))
	facts := make([]SessionUsage, len(entries))
	state := bounded(ctx, func(ctx context.Context) SessionUsage { return SessionUsage{State: client.versionState(ctx)} }).State
	var wg sync.WaitGroup
	for i, entry := range entries {
		wg.Add(1)
		go func(i int, entry cron.Session) {
			defer wg.Done()
			link, _ := (transcript.Transcript{Agent: entry.Agent, SessionID: entry.SessionID}).Link(cfg.BrowserURL)
			fact := SessionUsage{State: state}
			if state == "" {
				fact = bounded(ctx, func(ctx context.Context) SessionUsage {
					fact, _ := client.lookup(ctx, entry.SessionID, &entry.Agent)
					return fact
				})
			}
			facts[i] = fact
			result.Sessions[i] = RunSession{Agent: entry.Agent, SessionID: entry.SessionID, Step: entry.Step, URL: link, SessionUsage: fact}
		}(i, entry)
	}
	wg.Wait()
	total, err := aggregate(facts, result.SessionsIncomplete)
	if err != nil {
		return RunUsage{}, err
	}
	result.Total = total
	return result, nil
}

func bounded(ctx context.Context, call func(context.Context) SessionUsage) SessionUsage {
	failure := func() SessionUsage {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return SessionUsage{State: "budget_exhausted"}
		}
		return SessionUsage{State: "unavailable"}
	}
	if ctx.Err() != nil {
		return failure()
	}
	lookup, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	fact := call(lookup)
	if ctx.Err() != nil {
		return failure()
	}
	return fact
}

// Probe performs the operator's explicit on-demand diagnostic, not a startup probe.
func (s *Service) Probe(ctx context.Context) string {
	s.mu.RLock()
	client := s.current
	s.mu.RUnlock()
	if client == nil {
		return "off"
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	select {
	case s.probeSlots <- struct{}{}:
	case <-ctx.Done():
		return "unreachable"
	}
	defer func() { <-s.probeSlots }()
	return client.Probe(ctx)
}

// SameTarget compares only the configuration that cannot change on reload.
func (s *Service) SameTarget(cfg config.ResolvedAgentsView) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return sameTarget(s.cfg, cfg)
}

func sameTarget(a, b config.ResolvedAgentsView) bool {
	return a.URL == b.URL && a.BrowserURL == b.BrowserURL && slices.Equal(a.FormerURLs, b.FormerURLs)
}
