package agentsview

import (
	"context"
	"testing"
	"time"

	"go.kenn.io/kata/internal/db"
)

type workerStore struct {
	expired, claimed, guarded, retried, finished int
	claim                                        *db.ModelLookupClaim
	oneShot                                      bool
}

func (s *workerStore) ExpireModelLookups(context.Context) (int64, error) { s.expired++; return 0, nil }
func (s *workerStore) ClaimModelLookup(context.Context, string, string, time.Duration) (*db.ModelLookupClaim, error) {
	s.claimed++
	claim := s.claim
	if s.oneShot {
		s.claim = nil
	}
	return claim, nil
}
func (s *workerStore) GuardModelLookup(context.Context, string, string) (bool, error) {
	s.guarded++
	return false, nil
}
func (s *workerStore) RetryModelLookup(context.Context, string, string, time.Duration) (bool, error) {
	s.retried++
	return true, nil
}
func (s *workerStore) FinishModelLookup(context.Context, string, string, string, string, string, string, string) (bool, error) {
	s.finished++
	return true, nil
}

func TestModelWorkerExpiresWithoutTargetAndWhilePaused(t *testing.T) {
	s := &workerStore{}
	w := &ModelWorker{Store: s, Disabled: true}
	if err := w.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	w.Disabled = false
	w.pause("paused")
	if err := w.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	if s.expired != 2 || s.claimed != 0 {
		t.Fatalf("expiry=%d claims=%d", s.expired, s.claimed)
	}
}

func TestModelWorkerFencesBeforeDispatch(t *testing.T) {
	s := &workerStore{oneShot: true, claim: &db.ModelLookupClaim{UID: "event", Token: "token", Request: `{"state":"pending","archive_id":"archive","principal":"principal","agent":"codex","session_id":"123e4567-e89b-12d3-a456-426614174000","written_at":"2026-01-01T00:00:00Z","attempts":0}`}}
	w := &ModelWorker{Store: s, Identity: AttributionIdentity{ArchiveID: "archive", Principal: "principal"}}
	if err := w.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	if s.guarded != 1 || s.finished != 0 || s.retried != 0 {
		t.Fatalf("guard=%d finish=%d retry=%d", s.guarded, s.finished, s.retried)
	}
}

func TestModelWorkerBackoffBounded(t *testing.T) {
	if modelRetryDelay(0) != 5*time.Second || modelRetryDelay(100) != 15*time.Minute {
		t.Fatal("unexpected retry bounds")
	}
}
