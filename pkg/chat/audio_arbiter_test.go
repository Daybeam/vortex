package chat

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/daybeam/vortex/pkg/testwait"
)

// playGate is the shared harness for these tests: instead of sleeping and
// hoping the arbiter's goroutine got far enough, the fake play func reports
// entry on `started` and then blocks until the test releases it. Every wait
// becomes "the play func was entered", which is the actual precondition.
type playGate struct {
	mu      sync.Mutex
	played  []string
	started chan string
	release chan struct{}
}

func newPlayGate(t *testing.T, buffer int) *playGate {
	t.Helper()
	g := &playGate{
		started: make(chan string, buffer),
		release: make(chan struct{}),
	}
	t.Cleanup(func() { g.unblock() })
	return g
}

// play blocks on release (or the arbiter's stop signal / ctx) after recording.
func (g *playGate) play(ctx context.Context, data []byte, format string, stopCh <-chan struct{}) error {
	label := string(data)
	g.mu.Lock()
	g.played = append(g.played, label)
	g.mu.Unlock()
	g.started <- label
	select {
	case <-g.release:
		return nil
	case <-stopCh:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (g *playGate) unblock() {
	g.mu.Lock()
	defer g.mu.Unlock()
	select {
	case <-g.release:
	default:
		close(g.release)
	}
}

func (g *playGate) snapshot() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.played...)
}

// expectStart waits for the next play entry and asserts its label.
func (g *playGate) expectStart(t *testing.T, want string) {
	t.Helper()
	select {
	case got := <-g.started:
		if got != want {
			t.Fatalf("play func entered with %q, want %q", got, want)
		}
	case <-time.After(testwait.DefaultTimeout):
		t.Fatalf("play func was never entered for %q", want)
	}
}

func TestAudioArbiter_UrgentPreemptsNormal(t *testing.T) {
	g := newPlayGate(t, 8)
	a := NewAudioArbiterWithPlayFunc(g.play)

	go func() { _ = a.Play(context.Background(), []byte("normal1"), "wav", PriorityNormal) }()
	g.expectStart(t, "normal1")

	// normal1 is holding the player; urgent must still be played immediately.
	go func() { _ = a.Play(context.Background(), []byte("urgent1"), "wav", PriorityUrgent) }()
	g.expectStart(t, "urgent1")

	g.unblock()

	testwait.ForDefault(t, func() bool { return len(g.snapshot()) >= 2 }, "both plays recorded")
	played := g.snapshot()
	if played[0] != "normal1" {
		t.Errorf("first play should be normal1, got %q", played[0])
	}
	if played[1] != "urgent1" {
		t.Errorf("second play should be urgent1 (preempted), got %q", played[1])
	}
}

func TestAudioArbiter_StopChanNoResidue(t *testing.T) {
	var stopHit atomic.Int32
	entered := make(chan struct{}, 4)
	playFunc := func(ctx context.Context, data []byte, format string, stopCh <-chan struct{}) error {
		entered <- struct{}{}
		select {
		case <-stopCh:
			stopHit.Add(1)
			return nil
		case <-time.After(20 * time.Millisecond):
			return nil
		}
	}

	a := NewAudioArbiterWithPlayFunc(playFunc)

	go func() { _ = a.Play(context.Background(), []byte("first"), "wav", PriorityNormal) }()
	select {
	case <-entered:
	case <-time.After(testwait.DefaultTimeout):
		t.Fatal("first play never started")
	}

	a.Stop()
	testwait.ForDefault(t, func() bool { return stopHit.Load() == 1 }, "stop reached the running play")

	if err := a.Play(context.Background(), []byte("second"), "wav", PriorityNormal); err != nil {
		t.Errorf("second play should succeed, got error: %v", err)
	}
	select {
	case <-entered:
	case <-time.After(testwait.DefaultTimeout):
		t.Fatal("second play never started")
	}
	testwait.ForDefault(t, func() bool { return stopHit.Load() == 1 }, "second play not cancelled by the stale stop")
}

func TestAudioArbiter_CancelledItemNotPlayed(t *testing.T) {
	g := newPlayGate(t, 8)
	a := NewAudioArbiterWithPlayFunc(g.play)

	go func() { _ = a.Play(context.Background(), []byte("normal1"), "wav", PriorityNormal) }()
	g.expectStart(t, "normal1")

	cancelCtx, cancel := context.WithCancel(context.Background())
	go func() { _ = a.Play(cancelCtx, []byte("normal2"), "wav", PriorityNormal) }()

	// normal1 still holds the player, so normal2 can only be waiting in the queue.
	testwait.ForDefault(t, func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		return len(a.queue) == 1
	}, "normal2 queued")
	cancel()

	// Cancellation is cooperative: Play only flips `cancelled` when its own
	// select observes ctx.Done. Wait for that flag instead of sleeping, else the
	// queue drain below could legitimately start the item first.
	testwait.ForDefault(t, func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		return len(a.queue) == 1 && a.queue[0].cancelled.Load()
	}, "queued item flagged cancelled")

	g.unblock()

	// Drain: once normal1 finished, the queue must stay empty (the cancelled item
	// was dropped) and normal2 must never reach the play func.
	testwait.ForDefault(t, func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		return a.current == nil && len(a.queue) == 0
	}, "arbiter idle")

	for _, p := range g.snapshot() {
		if p == "normal2" {
			t.Error("cancelled item should not be played")
		}
	}
}

func TestAudioArbiter_QueueLimit(t *testing.T) {
	g := newPlayGate(t, 8)
	a := NewAudioArbiterWithPlayFunc(g.play)

	go func() { _ = a.Play(context.Background(), []byte("first"), "wav", PriorityNormal) }()
	g.expectStart(t, "first")

	for i := 0; i < maxQueueLen+5; i++ {
		go func() { _ = a.Play(context.Background(), []byte("queued"), "wav", PriorityNormal) }()
	}

	testwait.ForDefault(t, func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		return len(a.queue) >= maxQueueLen
	}, "queue filled to its limit")

	a.mu.Lock()
	queueLen := len(a.queue)
	a.mu.Unlock()
	if queueLen > maxQueueLen {
		t.Errorf("queue length %d exceeds max %d", queueLen, maxQueueLen)
	}

	g.unblock()
}

func TestAudioArbiter_StopClearsQueue(t *testing.T) {
	g := newPlayGate(t, 8)
	a := NewAudioArbiterWithPlayFunc(g.play)

	go func() { _ = a.Play(context.Background(), []byte("first"), "wav", PriorityNormal) }()
	g.expectStart(t, "first")

	for i := 0; i < 5; i++ {
		go func() { _ = a.Play(context.Background(), []byte("queued"), "wav", PriorityNormal) }()
	}

	testwait.ForDefault(t, func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		return len(a.queue) == 5
	}, "all five items queued behind the running play")

	a.Stop()

	a.mu.Lock()
	queueLen := len(a.queue)
	a.mu.Unlock()
	if queueLen != 0 {
		t.Errorf("queue should be empty after Stop, got %d items", queueLen)
	}

	g.unblock()
}
