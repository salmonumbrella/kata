package main

import (
	"context"
	"testing"
)

func TestModelGenerationInvalidatesBeforeJoin(t *testing.T) {
	var owner modelGenerationOwner
	started := make(chan *modelGeneration, 1)
	cancelled := make(chan struct{})
	release := make(chan struct{})
	owner.replace(t.Context(), func(ctx context.Context, g *modelGeneration) {
		started <- g
		<-ctx.Done()
		close(cancelled)
		<-release
	})
	old := <-started
	finished := make(chan struct{})
	go func() {
		owner.replace(t.Context(), nil)
		close(finished)
	}()
	<-cancelled
	if owner.currentGeneration(old, func() { t.Error("stale generation admitted") }) {
		t.Error("old generation remains current")
	}
	select {
	case <-finished:
		t.Fatal("replacement did not join old work")
	default:
	}
	close(release)
	<-finished
}

func TestModelGenerationSerializesReplacement(t *testing.T) {
	var owner modelGenerationOwner
	started := make(chan *modelGeneration, 2)
	owner.replace(t.Context(), func(ctx context.Context, g *modelGeneration) {
		started <- g
		<-ctx.Done()
	})
	old := <-started
	owner.replace(t.Context(), func(ctx context.Context, g *modelGeneration) {
		started <- g
		<-ctx.Done()
	})
	next := <-started
	if owner.currentGeneration(old, func() {}) {
		t.Fatal("old generation admitted")
	}
	if !owner.currentGeneration(next, func() {}) {
		t.Fatal("new generation rejected")
	}
	owner.replace(t.Context(), nil)
}
