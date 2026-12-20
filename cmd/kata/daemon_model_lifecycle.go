package main

import (
	"context"
	"sync"
)

// modelGenerationOwner serializes generation replacement. It owns no credentials
// or identity; publication and dispatch remain disabled until their callers can
// share this boundary. A generation's work must return after cancellation.
// The zero value is ready to use.
type modelGenerationOwner struct {
	reload  sync.Mutex
	mu      sync.Mutex
	current *modelGeneration
}

type modelGeneration struct {
	cancel context.CancelFunc
	ctx    context.Context
	done   chan struct{}
}

// replace invalidates synchronously, cancels and joins old work, then starts
// new work. A nil start leaves the owner invalidated. Call without holding a
// service mutex: old work may need that mutex to exit.
func (o *modelGenerationOwner) replace(ctx context.Context, start func(context.Context, *modelGeneration)) {
	o.reload.Lock()
	defer o.reload.Unlock()
	o.mu.Lock()
	old := o.current
	o.current = nil
	o.mu.Unlock()
	if old != nil {
		old.cancel()
		<-old.done
	}
	if start == nil || ctx.Err() != nil {
		return
	}
	workCtx, cancel := context.WithCancel(ctx)
	g := &modelGeneration{cancel: cancel, ctx: workCtx, done: make(chan struct{})}
	o.mu.Lock()
	o.current = g
	o.mu.Unlock()
	go func() {
		defer close(g.done)
		defer cancel()
		start(workCtx, g)
	}()
}

// currentGeneration executes f only while g is current and uncancelled. The
// callback must be brief, must not block, and must not call back into o. Any
// eventual publication must use this same lock and be cleared on invalidation.
func (o *modelGenerationOwner) currentGeneration(g *modelGeneration, f func()) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if g == nil || o.current != g || g.ctx.Err() != nil {
		return false
	}
	f()
	return true
}
