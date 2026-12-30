package chat

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

const (
	maxQueueLen  = 100
	queueItemTTL = 5 * time.Minute
)

type AudioPriority int

const (
	PriorityNormal AudioPriority = 0
	PriorityUrgent AudioPriority = 1
)

type PlayFunc func(ctx context.Context, data []byte, format string, stopCh <-chan struct{}) error

type AudioArbiter struct {
	mu       sync.Mutex
	playing  bool
	current  *audioItem
	queue    []*audioItem
	stopChan chan struct{}
	playFunc PlayFunc
}

type audioItem struct {
	data       []byte
	format     string
	priority   AudioPriority
	done       chan error
	cancelled  atomic.Bool
	enqueuedAt time.Time
}

func NewAudioArbiter() *AudioArbiter {
	return &AudioArbiter{
		stopChan: make(chan struct{}, 1),
		playFunc: defaultPlayFunc,
	}
}

func NewAudioArbiterWithPlayFunc(pf PlayFunc) *AudioArbiter {
	return &AudioArbiter{
		stopChan: make(chan struct{}, 1),
		playFunc: pf,
	}
}

func (a *AudioArbiter) Play(ctx context.Context, data []byte, format string, priority AudioPriority) error {
	item := &audioItem{
		data:       data,
		format:     format,
		priority:   priority,
		done:       make(chan error, 1),
		enqueuedAt: time.Now(),
	}

	a.mu.Lock()
	if priority == PriorityUrgent && a.playing && a.current != nil && a.current.priority == PriorityNormal {
		select {
		case a.stopChan <- struct{}{}:
		default:
		}
	}
	if a.playing {
		if priority == PriorityUrgent {
			a.queue = append([]*audioItem{item}, a.queue...)
		} else {
			a.queue = append(a.queue, item)
		}
		if len(a.queue) > maxQueueLen {
			dropped := a.queue[len(a.queue)-1]
			dropped.done <- nil
			a.queue = a.queue[:len(a.queue)-1]
		}
		a.mu.Unlock()
		select {
		case err := <-item.done:
			return err
		case <-ctx.Done():
			item.cancelled.Store(true)
			return ctx.Err()
		}
	}
	a.playing = true
	a.current = item
	a.mu.Unlock()

	err := a.playItem(ctx, item)

	a.mu.Lock()
	a.current = nil
	a.playing = false
	// Dequeue under the lock, then release it exactly once, and only then start
	// the next goroutine.
	//
	// The previous shape unlocked inside the loop and then decided whether to
	// unlock again by reading a.playing *after* that unlock. Two consequences,
	// both real: an unsynchronised read racing with advanceQueue's
	// `a.playing = false` (Docker -race, 2026-12-24), and — if the goroutine it
	// had just started finished first — a second Unlock on an already unlocked
	// mutex, which is a fatal error rather than a recoverable panic. The local
	// flag makes the number of unlocks a property of this function's control
	// flow instead of a property of shared state another goroutine can change.
	var next *audioItem
	started := false
	for len(a.queue) > 0 {
		candidate := a.queue[0]
		a.queue = a.queue[1:]
		if candidate.cancelled.Load() || time.Since(candidate.enqueuedAt) > queueItemTTL {
			candidate.done <- nil
			continue
		}
		a.playing = true
		a.current = candidate
		next = candidate
		started = true
		break
	}
	a.mu.Unlock()

	if started {
		go func(item *audioItem) {
			playCtx, playCancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer playCancel()
			_ = a.playItem(playCtx, item)
			item.done <- nil
			a.advanceQueue()
		}(next)
	}

	return err
}

func (a *AudioArbiter) playItem(ctx context.Context, item *audioItem) error {
	if a.playFunc == nil {
		return nil
	}
	select {
	case <-a.stopChan:
	default:
	}
	return a.playFunc(ctx, item.data, item.format, a.stopChan)
}

func defaultPlayFunc(ctx context.Context, data []byte, format string, stopCh <-chan struct{}) error {
	player := getAudioPlayer(format)
	if player == nil {
		return nil
	}

	tmpFile, err := writeTempAudio(data, format)
	if err != nil {
		return err
	}
	defer removeTempFile(tmpFile)

	cmd := exec.CommandContext(ctx, player[0], player[1:]...)
	cmd.Args = append(cmd.Args, tmpFile)

	done := make(chan error, 1)
	go func() {
		done <- cmd.Run()
	}()

	select {
	case err := <-done:
		return err
	case <-stopCh:
		_ = cmd.Process.Kill()
		return nil
	case <-ctx.Done():
		_ = cmd.Process.Kill()
		return ctx.Err()
	}
}

func (a *AudioArbiter) advanceQueue() {
	a.mu.Lock()
	a.current = nil
	a.playing = false
	for len(a.queue) > 0 {
		next := a.queue[0]
		a.queue = a.queue[1:]
		if next.cancelled.Load() {
			next.done <- nil
			continue
		}
		if time.Since(next.enqueuedAt) > queueItemTTL {
			next.done <- nil
			continue
		}
		a.playing = true
		a.current = next
		a.mu.Unlock()
		go func(item *audioItem) {
			playCtx, playCancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer playCancel()
			_ = a.playItem(playCtx, item)
			item.done <- nil
			a.advanceQueue()
		}(next)
		return
	}
	a.mu.Unlock()
}

func (a *AudioArbiter) Stop() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.playing {
		select {
		case a.stopChan <- struct{}{}:
		default:
		}
	}
	for _, item := range a.queue {
		item.done <- nil
	}
	a.queue = nil
}

func getAudioPlayer(format string) []string {
	switch runtime.GOOS {
	case "windows":
		return []string{"rundll32", "user32.dll,PlaySoundW"}
	case "linux":
		for _, cmd := range []string{"paplay", "aplay"} {
			if _, err := exec.LookPath(cmd); err == nil {
				return []string{cmd}
			}
		}
	case "darwin":
		if _, err := exec.LookPath("afplay"); err == nil {
			return []string{"afplay"}
		}
	}
	return nil
}

func writeTempAudio(data []byte, format string) (string, error) {
	ext := "." + format
	if format == "" {
		ext = ".wav"
	}
	f, err := os.CreateTemp("", "vortex_audio_*"+ext)
	if err != nil {
		return "", err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(f.Name())
		return "", err
	}
	f.Close()
	return f.Name(), nil
}

func removeTempFile(path string) {
	os.Remove(path)
}
