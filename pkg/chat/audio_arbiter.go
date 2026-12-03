package chat

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"time"
)

// AudioPriority controls preemption in the AudioArbiter.
// See docs/completed/2026-11-30/CHAT_MODALITY_AND_ACTOR_DESIGN.md §4.
type AudioPriority int

const (
	PriorityNormal AudioPriority = 0 // queues behind current; can be interrupted
	PriorityUrgent AudioPriority = 1 // interrupts current; cannot be interrupted
)

// PlayFunc is the actual audio playback function. It receives the audio
// data, format, and a stop channel. It should return when playback is
// complete or when stopCh is closed.
type PlayFunc func(ctx context.Context, data []byte, format string, stopCh <-chan struct{}) error

// AudioArbiter serializes audio playback with priority-based preemption.
// Only one audio item plays at a time; urgent items preempt normal ones.
//
// See docs/completed/2026-11-30/CHAT_MODALITY_PHASE_1_AND_3_PLAN.md §1.3 P1-S3.
type AudioArbiter struct {
	mu       sync.Mutex
	playing  bool
	current  *audioItem
	queue    []*audioItem
	stopChan chan struct{} // signals current playback to stop
	playFunc PlayFunc
}

type audioItem struct {
	data     []byte
	format   string
	priority AudioPriority
	done     chan error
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

// Play enqueues audio for playback. If priority is Urgent, any currently
// playing Normal-priority audio is interrupted. Blocks until playback
// completes (or is interrupted). Returns nil on success, context.Canceled
// if interrupted by a higher-priority item.
func (a *AudioArbiter) Play(ctx context.Context, data []byte, format string, priority AudioPriority) error {
	item := &audioItem{
		data:     data,
		format:   format,
		priority: priority,
		done:     make(chan error, 1),
	}

	a.mu.Lock()
	if priority == PriorityUrgent && a.playing && a.current != nil && a.current.priority == PriorityNormal {
		select {
		case a.stopChan <- struct{}{}:
		default:
		}
	}
	if a.playing {
		a.queue = append(a.queue, item)
		a.mu.Unlock()
		select {
		case err := <-item.done:
			return err
		case <-ctx.Done():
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
	// Start next queued item
	if len(a.queue) > 0 {
		next := a.queue[0]
		a.queue = a.queue[1:]
		a.playing = true
		a.current = next
		a.mu.Unlock()
		go func() {
			playCtx, playCancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer playCancel()
			_ = a.playItem(playCtx, next)
			next.done <- nil
			a.advanceQueue()
		}()
	} else {
		a.mu.Unlock()
	}

	return err
}

func (a *AudioArbiter) playItem(ctx context.Context, item *audioItem) error {
	if a.playFunc == nil {
		return nil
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
	if len(a.queue) > 0 {
		next := a.queue[0]
		a.queue = a.queue[1:]
		a.playing = true
		a.current = next
		a.mu.Unlock()
		go func() {
			playCtx, playCancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer playCancel()
			_ = a.playItem(playCtx, next)
			next.done <- nil
			a.advanceQueue()
		}()
	} else {
		a.mu.Unlock()
	}
}

// Stop interrupts current playback and clears the queue.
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

// getAudioPlayer returns the platform-native audio player command for the
// given format. Returns nil if no suitable player is available.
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
