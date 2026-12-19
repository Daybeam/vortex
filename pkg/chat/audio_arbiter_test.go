package chat

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestAudioArbiter_UrgentPreemptsNormal(t *testing.T) {
	var played []string
	var mu sync.Mutex

	blockPlay := make(chan struct{})
	playFunc := func(ctx context.Context, data []byte, format string, stopCh <-chan struct{}) error {
		mu.Lock()
		played = append(played, string(data))
		mu.Unlock()
		select {
		case <-stopCh:
			return nil
		case <-blockPlay:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	a := NewAudioArbiterWithPlayFunc(playFunc)

	go func() {
		a.Play(context.Background(), []byte("normal1"), "wav", PriorityNormal)
	}()

	time.Sleep(50 * time.Millisecond)

	go func() {
		a.Play(context.Background(), []byte("urgent1"), "wav", PriorityUrgent)
	}()

	time.Sleep(50 * time.Millisecond)

	close(blockPlay)

	time.Sleep(50 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	if len(played) < 2 {
		t.Fatalf("expected at least 2 plays, got %d: %v", len(played), played)
	}
	if played[0] != "normal1" {
		t.Errorf("first play should be normal1, got %q", played[0])
	}
	if played[1] != "urgent1" {
		t.Errorf("second play should be urgent1 (preempted), got %q", played[1])
	}
}

func TestAudioArbiter_StopChanNoResidue(t *testing.T) {
	var stopHit atomic.Int32
	playFunc := func(ctx context.Context, data []byte, format string, stopCh <-chan struct{}) error {
		select {
		case <-stopCh:
			stopHit.Add(1)
			return nil
		case <-time.After(20 * time.Millisecond):
			return nil
		}
	}

	a := NewAudioArbiterWithPlayFunc(playFunc)

	go func() {
		a.Play(context.Background(), []byte("first"), "wav", PriorityNormal)
	}()

	time.Sleep(5 * time.Millisecond)

	a.Stop()

	time.Sleep(30 * time.Millisecond)

	err := a.Play(context.Background(), []byte("second"), "wav", PriorityNormal)
	if err != nil {
		t.Errorf("second play should succeed, got error: %v", err)
	}

	if stopHit.Load() > 1 {
		t.Errorf("stop signal should not have been received by second play, stopHit=%d", stopHit.Load())
	}
}

func TestAudioArbiter_CancelledItemNotPlayed(t *testing.T) {
	var played []string
	var mu sync.Mutex

	blockPlay := make(chan struct{})
	playFunc := func(ctx context.Context, data []byte, format string, stopCh <-chan struct{}) error {
		mu.Lock()
		played = append(played, string(data))
		mu.Unlock()
		<-blockPlay
		return nil
	}

	a := NewAudioArbiterWithPlayFunc(playFunc)

	go func() {
		a.Play(context.Background(), []byte("normal1"), "wav", PriorityNormal)
	}()

	time.Sleep(50 * time.Millisecond)

	cancelCtx, cancel := context.WithCancel(context.Background())
	go func() {
		a.Play(cancelCtx, []byte("normal2"), "wav", PriorityNormal)
	}()

	time.Sleep(50 * time.Millisecond)
	cancel()

	time.Sleep(50 * time.Millisecond)
	close(blockPlay)

	time.Sleep(100 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	for _, p := range played {
		if p == "normal2" {
			t.Error("cancelled item should not be played")
		}
	}
}

func TestAudioArbiter_QueueLimit(t *testing.T) {
	blockPlay := make(chan struct{})
	playFunc := func(ctx context.Context, data []byte, format string, stopCh <-chan struct{}) error {
		<-blockPlay
		return nil
	}

	a := NewAudioArbiterWithPlayFunc(playFunc)

	go func() {
		a.Play(context.Background(), []byte("first"), "wav", PriorityNormal)
	}()

	time.Sleep(50 * time.Millisecond)

	for i := 0; i < maxQueueLen+5; i++ {
		go func() {
			a.Play(context.Background(), []byte("queued"), "wav", PriorityNormal)
		}()
	}

	time.Sleep(100 * time.Millisecond)

	a.mu.Lock()
	queueLen := len(a.queue)
	a.mu.Unlock()

	if queueLen > maxQueueLen {
		t.Errorf("queue length %d exceeds max %d", queueLen, maxQueueLen)
	}

	close(blockPlay)
}

func TestAudioArbiter_StopClearsQueue(t *testing.T) {
	blockPlay := make(chan struct{})
	playFunc := func(ctx context.Context, data []byte, format string, stopCh <-chan struct{}) error {
		<-blockPlay
		return nil
	}

	a := NewAudioArbiterWithPlayFunc(playFunc)

	go func() {
		a.Play(context.Background(), []byte("first"), "wav", PriorityNormal)
	}()

	time.Sleep(50 * time.Millisecond)

	for i := 0; i < 5; i++ {
		go func() {
			a.Play(context.Background(), []byte("queued"), "wav", PriorityNormal)
		}()
	}

	time.Sleep(50 * time.Millisecond)

	a.Stop()

	a.mu.Lock()
	queueLen := len(a.queue)
	a.mu.Unlock()

	if queueLen != 0 {
		t.Errorf("queue should be empty after Stop, got %d items", queueLen)
	}

	close(blockPlay)
}
