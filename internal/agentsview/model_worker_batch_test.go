package agentsview

import (
	"testing"

	"go.kenn.io/kata/internal/db"
)

// A fenced claim is safe to return repeatedly: the worker must yield after a
// bounded number of attempts even when the queue never appears empty.
func TestModelWorkerBatchBoundAndExpiryCadence(t *testing.T) {
	s := &workerStore{claim: &db.ModelLookupClaim{UID: "event", Token: "token", Request: `{"state":"pending","archive_id":"archive","principal":"principal","agent":"codex","session_id":"123e4567-e89b-12d3-a456-426614174000","written_at":"2026-01-01T00:00:00Z","attempts":0}`}}
	w := &ModelWorker{Store: s, Identity: AttributionIdentity{ArchiveID: "archive", Principal: "principal"}}
	more, err := w.SweepBatch(t.Context())
	if err != nil || !more || s.claimed != 64 || s.expired != 1 {
		t.Fatalf("sweep: more=%v err=%v claims=%d expiry=%d", more, err, s.claimed, s.expired)
	}
	more, err = w.DispatchBatch(t.Context())
	if err != nil || !more || s.claimed != 128 || s.expired != 1 {
		t.Fatalf("dispatch: more=%v err=%v claims=%d expiry=%d", more, err, s.claimed, s.expired)
	}
	s.claim = nil
	more, err = w.DispatchBatch(t.Context())
	if err != nil || more || s.claimed != 129 || s.expired != 1 {
		t.Fatalf("empty dispatch: more=%v err=%v claims=%d expiry=%d", more, err, s.claimed, s.expired)
	}
}

func TestModelWorkerDisabledBatchExpiresWithoutDispatch(t *testing.T) {
	s := &workerStore{claim: &db.ModelLookupClaim{}}
	w := &ModelWorker{Store: s, Disabled: true}
	more, err := w.SweepBatch(t.Context())
	if err != nil || more || s.expired != 1 || s.claimed != 0 {
		t.Fatalf("more=%v err=%v expiry=%d claims=%d", more, err, s.expired, s.claimed)
	}
}
