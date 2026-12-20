package main

import (
	"context"
	"errors"
	"log"
	"time"

	"go.kenn.io/kata/internal/agentsview"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
)

// startModelWorker owns periodic expiry independently of identity and dispatch.
func startModelWorker(ctx context.Context, workers *daemonWorkerGroup, store db.Storage, _ *daemon.EventBroadcaster, logger *log.Logger) chan<- struct{} {
	reload := make(chan struct{}, 1)
	queue, ok := store.(db.ModelLookupStore)
	if !ok {
		logger.Printf("model attribution expiry unavailable: store does not support lookup queue")
		return reload
	}
	workers.Go(func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		expire := func() {
			if _, err := queue.ExpireModelLookups(ctx); err != nil && ctx.Err() == nil {
				logger.Printf("model attribution expiry failed: %v", err)
			}
		}
		expire()
		for {
			select {
			case <-ctx.Done():
				return
			case <-reload:
				expire()
			case <-ticker.C:
				expire()
			}
		}
	})
	return reload
}

// startModelIdentityGeneration acquires identity away from write requests and
// runs dispatch for that generation. The owner joins it before replacement.
func startModelIdentityGeneration(ctx context.Context, owner *modelGenerationOwner, service *agentsview.Service, store db.Storage, broadcaster *daemon.EventBroadcaster, logger *log.Logger, ready func(bool)) {
	queue, _ := store.(db.ModelLookupStore)
	startModelIdentityGenerationWithQueue(ctx, owner, service, queue, broadcaster, logger, true, ready)
}

// Before draining another full batch, honor cancellation and an overdue sweep.
func modelBatchContinuation(ctx, generation context.Context, ticks <-chan time.Time) (bool, bool) {
	if ctx.Err() != nil || generation.Err() != nil {
		return false, false
	}
	select {
	case <-ctx.Done():
		return false, false
	case <-generation.Done():
		return false, false
	case <-ticks:
		return true, true
	default:
		return true, false
	}
}

func expireModelLookupsUntilReady(ctx context.Context, queue db.ModelLookupStore, logger *log.Logger, delay time.Duration) bool {
	for {
		_, err := queue.ExpireModelLookups(ctx)
		if err == nil {
			return true
		}
		if ctx.Err() != nil {
			return false
		}
		logger.Printf("model attribution expiry failed: %v", err)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return false
		case <-timer.C:
		}
	}
}

func startModelIdentityGenerationWithQueue(ctx context.Context, owner *modelGenerationOwner, service *agentsview.Service, queue db.ModelLookupStore, broadcaster *daemon.EventBroadcaster, logger *log.Logger, enabled bool, ready ...func(bool)) {
	owner.replace(ctx, func(ctx context.Context, _ *modelGeneration) {
		for {
			attempt, cancel := context.WithTimeout(ctx, 5*time.Second)
			_, err := service.VerifiedIdentity(attempt)
			cancel()
			if ctx.Err() != nil {
				return
			}
			if agentsview.IsPermanentAttributionError(err) || errors.Is(err, agentsview.ErrDisabled) {
				logger.Printf("model attribution identity requires reload")
				return
			}
			if err == nil {
				if !enabled {
					<-ctx.Done()
					return
				}
				snapshot, ok := service.IdentitySnapshot()
				if !ok || queue == nil {
					return
				}
				changed := func() bool {
					dispatchCtx, cancelDispatch := context.WithCancel(ctx)
					stopInvalidation := context.AfterFunc(snapshot.Context, cancelDispatch)
					defer cancelDispatch()
					defer stopInvalidation()
					worker := &agentsview.ModelWorker{Store: queue, Config: snapshot.Config, TrustPrivate: snapshot.TrustPrivate, Identity: snapshot.Identity}
					sub := broadcaster.Subscribe(daemon.SubFilter{})
					defer func() { sub.Unsub() }()
					ticker := time.NewTicker(time.Minute)
					defer ticker.Stop()
					setReady := func(value bool) {
						if len(ready) > 0 && ready[0] != nil {
							ready[0](value)
						}
					}
					defer setReady(false)
					sweep := true
					for ctx.Err() == nil && snapshot.Context.Err() == nil {
						if sweep {
							setReady(false)
							if !expireModelLookupsUntilReady(dispatchCtx, queue, logger, time.Minute) {
								return false
							}
							refreshCtx, cancelRefresh := context.WithTimeout(dispatchCtx, 5*time.Second)
							err := service.RefreshIdentity(refreshCtx, snapshot)
							cancelRefresh()
							if err != nil {
								setReady(false)
								if errors.Is(err, agentsview.ErrAttributionIdentityChanged) {
									return true
								}
								if agentsview.IsPermanentAttributionError(err) || errors.Is(err, agentsview.ErrDisabled) {
									return false
								}
								if dispatchCtx.Err() != nil {
									return false
								}
								logger.Printf("model attribution identity refresh failed")
								timer := time.NewTimer(time.Minute)
								select {
								case <-dispatchCtx.Done():
									if !timer.Stop() {
										<-timer.C
									}
									return false
								case <-timer.C:
								}
								continue
							}
							setReady(true)
							sweep = false
						}
						more, err := worker.DispatchBatch(dispatchCtx)
						if errors.Is(err, agentsview.ErrBoundIdentityMismatch) {
							setReady(false)
							sweep = true
							continue
						}
						if err != nil && ctx.Err() == nil {
							logger.Printf("model attribution dispatch failed: %v", err)
						}
						if paused, _ := worker.Status(); paused {
							return false
						}
						if more && err == nil {
							keepGoing, due := modelBatchContinuation(ctx, snapshot.Context, ticker.C)
							if !keepGoing {
								return false
							}
							if due {
								sweep = true
							}
							continue
						}
						select {
						case <-ctx.Done():
							return false
						case <-snapshot.Context.Done():
							return false
						case <-ticker.C:
							sweep = true
						case _, open := <-sub.Ch:
							for i := 0; open && i < 256; i++ {
								select {
								case _, open = <-sub.Ch:
								default:
									i = 256
								}
							}
							if !open {
								sub.Unsub()
								sub = broadcaster.Subscribe(daemon.SubFilter{})
							}
						}
					}
					return false
				}()
				if changed && ctx.Err() == nil && service.RenewChangedIdentity(snapshot) {
					continue
				}
				return
			}
			timer := time.NewTimer(time.Minute)
			select {
			case <-ctx.Done():
				if !timer.Stop() {
					<-timer.C
				}
				return
			case <-timer.C:
			}
		}
	})
}
