package core

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/daybeam/vortex/store"
)

// Regression tests for H1: fire-and-forget goroutines tracked via WaitGroup.
//
// Before the fix, DirectedEngine spawned background goroutines via bare `go
// s.foo()` for embedding updates, node folding, and reflection. Stop() only
// cancelled the lifecycle context but never waited for these goroutines to
// drain, so a process could exit while a goroutine was mid-write, corrupting
// on-disk state. The fix added bgWg sync.WaitGroup + goBackground() helper;
// Stop() now calls s.bgWg.Wait() after cancelling lifecycleCtx.

// TestDirectedEngine_GoBackground_StopWaitsForGoroutine verifies that Stop()
// blocks until a goroutine launched via goBackground() has fully returned.
// This is the core invariant of the H1 fix: no background work is left
// in-flight after Stop() returns.
func TestDirectedEngine_GoBackground_StopWaitsForGoroutine(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	s := &DirectedEngine{
		lifecycleCtx:    ctx,
		lifecycleCancel: cancel,
	}

	var completed int32
	ready := make(chan struct{})
	// release holds the work in flight until the test decides it may finish, so
	// "Stop waits" is asserted against a goroutine that is definitely still
	// running instead of one that sleeps "long enough" (100ms) to be noticed.
	release := make(chan struct{})

	s.goBackground(func() {
		close(ready)
		<-release
		atomic.StoreInt32(&completed, 1)
	})

	<-ready // ensure goroutine has started
	stopped := make(chan struct{})
	go func() {
		s.Stop()
		close(stopped)
	}()

	// Stop must not return while tracked work is still in flight.
	select {
	case <-stopped:
		close(release)
		t.Fatal("Stop() returned while a goBackground goroutine was still running — bgWg.Wait() is not being called")
	case <-time.After(50 * time.Millisecond):
	}

	close(release)

	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop() did not return after the goroutine completed — bgWg.Wait() is not honoured")
	}

	if atomic.LoadInt32(&completed) != 1 {
		t.Fatal("Stop() returned before the goBackground goroutine completed")
	}
}

// TestDirectedEngine_GoBackground_MultipleGoroutinesAllDrained verifies that
// Stop() waits for ALL tracked goroutines, not just the last one launched.
func TestDirectedEngine_GoBackground_MultipleGoroutinesAllDrained(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	s := &DirectedEngine{
		lifecycleCtx:    ctx,
		lifecycleCancel: cancel,
	}

	const n = 5
	var completed int32
	var ready sync.WaitGroup
	ready.Add(n)
	release := make(chan struct{})

	for i := 0; i < n; i++ {
		s.goBackground(func() {
			ready.Done()
			<-release
			atomic.AddInt32(&completed, 1)
		})
	}

	ready.Wait() // all goroutines started
	stopped := make(chan struct{})
	go func() {
		s.Stop()
		close(stopped)
	}()

	select {
	case <-stopped:
		close(release)
		t.Fatal("Stop() returned while goBackground goroutines were still running")
	case <-time.After(50 * time.Millisecond):
	}

	close(release)

	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop() did not return after all goroutines completed")
	}

	if got := atomic.LoadInt32(&completed); got != n {
		t.Fatalf("expected all %d goroutines to complete before Stop() returned, got %d", n, got)
	}
}

// TestDirectedEngine_Stop_NoTrackedGoroutines_NoBlock verifies that Stop()
// returns promptly when no background goroutines are tracked (bgWg.Wait()
// on a zero-count WaitGroup is an instant no-op).
func TestDirectedEngine_Stop_NoTrackedGoroutines_NoBlock(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	s := &DirectedEngine{
		lifecycleCtx:    ctx,
		lifecycleCancel: cancel,
	}

	done := make(chan struct{})
	go func() {
		s.Stop()
		close(done)
	}()
	select {
	case <-done:
		// good — Stop() returned immediately
	case <-time.After(2 * time.Second):
		t.Fatal("Stop() blocked for >2s with no tracked goroutines — bgWg.Wait() may be deadlocking")
	}
}

type blockingExperienceStore struct {
	store.IExperienceStore
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (s *blockingExperienceStore) WaitAsyncSaves() {
	s.once.Do(func() { close(s.entered) })
	<-s.release
}

// Regression for ENGINE_EVAL_VALIDATION_PLAN-2026-11-27.md Linux race cleanup
// failure: ExperienceStore persistence is tracked by its own WaitAsyncSaves, not
// the engine bgWg. Stop must drain it before callers remove storage directories.
func TestDirectedEngine_StopWaitsForExperienceStoreAsyncSaves(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	es := &blockingExperienceStore{entered: make(chan struct{}), release: make(chan struct{})}
	s := &DirectedEngine{lifecycleCtx: ctx, lifecycleCancel: cancel, expStore: es}

	done := make(chan struct{})
	go func() {
		s.Stop()
		close(done)
	}()
	defer func() {
		select {
		case <-es.release:
		default:
			close(es.release)
		}
	}()

	select {
	case <-es.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop returned without waiting for ExperienceStore async saves")
	}
	select {
	case <-done:
		t.Fatal("Stop returned while ExperienceStore async saves were still in flight")
	case <-time.After(50 * time.Millisecond):
	}
	close(es.release)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop did not return after ExperienceStore async saves drained")
	}
}

// TestDirectedEngine_Stop_LifecycleContextCancelled verifies that Stop()
// cancels the lifecycle context, which is what signals background goroutines
// to exit promptly (they should be checking lifecycleCtx).
func TestDirectedEngine_Stop_LifecycleContextCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	s := &DirectedEngine{
		lifecycleCtx:    ctx,
		lifecycleCancel: cancel,
	}

	if ctx.Err() != nil {
		t.Fatal("lifecycle context should not be cancelled before Stop()")
	}
	s.Stop()
	if ctx.Err() == nil {
		t.Fatal("lifecycle context should be cancelled after Stop()")
	}
}
