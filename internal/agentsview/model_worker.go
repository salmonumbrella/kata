package agentsview

import (
	"context"
	"encoding/json/v2"
	"errors"
	"sync"
	"time"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
)

// ModelWorker processes local attribution requests. Its owner supplies a verified
// identity and replaces the worker on reload after cancelling the old context.
// Sweep must not be called concurrently on the same worker.
type ModelWorker struct {
	Store        db.ModelLookupStore
	Config       config.ResolvedAgentsView
	TrustPrivate bool
	Identity     AttributionIdentity
	Disabled     bool
	mu           sync.Mutex
	paused       bool
	diagnostic   string
}

// Status exposes a bounded diagnostic without request identifiers or response bodies.
func (w *ModelWorker) Status() (bool, string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.paused, w.diagnostic
}

func (w *ModelWorker) pause(reason string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.paused, w.diagnostic = true, reason
}

type queuedModelRequest struct {
	State     string `json:"state"`
	ArchiveID string `json:"archive_id"`
	Principal string `json:"principal"`
	Agent     string `json:"agent"`
	SessionID string `json:"session_id"`
	CallID    string `json:"call_id"`
	WrittenAt string `json:"written_at"`
	Attempts  int    `json:"attempts"`
}

func modelRetryDelay(attempts int) time.Duration {
	delay := 5 * time.Second
	for i := 0; i < attempts && delay < 15*time.Minute; i++ {
		delay *= 2
	}
	if delay > 15*time.Minute {
		return 15 * time.Minute
	}
	return delay
}

// Sweep always expires old requests, even if dispatch is disabled or paused.
// It drains a bounded batch of due claims before yielding to its owner.
func (w *ModelWorker) Sweep(ctx context.Context) error {
	_, err := w.SweepBatch(ctx)
	return err
}

// SweepBatch reports whether the batch limit was reached and more work may be due.
func (w *ModelWorker) SweepBatch(ctx context.Context) (bool, error) {
	if w.Store == nil {
		return false, errors.New("model lookup store is required")
	}
	if _, err := w.Store.ExpireModelLookups(ctx); err != nil {
		return false, err
	}
	return w.DispatchBatch(ctx)
}

// DispatchBatch drains due work without running the periodic expiry scan.
func (w *ModelWorker) DispatchBatch(ctx context.Context) (bool, error) {
	if w.Store == nil {
		return false, errors.New("model lookup store is required")
	}
	for range 64 {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		processed, err := w.sweepOne(ctx)
		if err != nil {
			return false, err
		}
		if !processed {
			return false, nil
		}
	}
	return true, nil
}

func (w *ModelWorker) sweepOne(ctx context.Context) (bool, error) {
	paused, _ := w.Status()
	if w.Disabled || paused || w.Identity.Validate() != nil {
		return false, nil
	}
	claim, err := w.Store.ClaimModelLookup(ctx, w.Identity.ArchiveID, w.Identity.Principal, 30*time.Second)
	if err != nil || claim == nil {
		return false, err
	}
	var q queuedModelRequest
	if json.Unmarshal([]byte(claim.Request), &q) != nil || q.State != "pending" || q.ArchiveID != w.Identity.ArchiveID || q.Principal != w.Identity.Principal || q.Attempts < 0 {
		w.pause("invalid queued attribution request")
		_, err = w.Store.RetryModelLookup(ctx, claim.UID, claim.Token, 15*time.Minute)
		return true, err
	}
	req := InvocationModelRequest{Agent: q.Agent, SessionID: q.SessionID, At: q.WrittenAt, CallID: q.CallID, ArchiveID: q.ArchiveID, Principal: q.Principal}
	if req.Validate() != nil {
		w.pause("invalid queued attribution request")
		_, err = w.Store.RetryModelLookup(ctx, claim.UID, claim.Token, 15*time.Minute)
		return true, err
	}
	ok, err := w.Store.GuardModelLookup(ctx, claim.UID, claim.Token)
	if err != nil || !ok {
		return true, err
	}
	result, err := BoundInvocation(ctx, w.Config, w.TrustPrivate, w.Identity, req, func(ctx context.Context) error {
		ok, err := w.Store.GuardModelLookup(ctx, claim.UID, claim.Token)
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("model lookup lease expired")
		}
		return nil
	})
	if err != nil {
		if ctx.Err() != nil {
			return true, ctx.Err()
		}
		if errors.Is(err, ErrBoundIdentityMismatch) {
			if _, retryErr := w.Store.RetryModelLookup(ctx, claim.UID, claim.Token, modelRetryDelay(q.Attempts)); retryErr != nil {
				return true, errors.Join(ErrBoundIdentityMismatch, retryErr)
			}
			return true, ErrBoundIdentityMismatch
		}
		if _, ok := errors.AsType[*attributionPermanentError](err); ok {
			w.pause("attribution service requires attention")
		}
		_, err = w.Store.RetryModelLookup(ctx, claim.UID, claim.Token, modelRetryDelay(q.Attempts))
		return true, err
	}
	if result.State == "unavailable" && (result.Reason == "not_ingested" || result.Reason == "session_not_found") {
		_, err = w.Store.RetryModelLookup(ctx, claim.UID, claim.Token, modelRetryDelay(q.Attempts))
		return true, err
	}
	_, err = w.Store.FinishModelLookup(ctx, claim.UID, claim.Token, result.State, result.Reason, result.Model, result.Agent, result.MatchedBy)
	return true, err
}
