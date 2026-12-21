package shutdown

import (
	"context"
	"io"
	"os"
	"sync"
	"testing"
)

// mockCloser tracks whether Close() was called, and unblocks any waiter — the
// way a real stdin read returns once the pipe is closed.
type mockCloser struct {
	closed bool
	done   chan struct{}
	once   sync.Once
}

func (m *mockCloser) Close() error {
	m.closed = true
	if m.done != nil {
		m.once.Do(func() { close(m.done) })
	}
	return nil
}

func newMockCloser() *mockCloser { return &mockCloser{done: make(chan struct{})} }

// TestWaitForServerOrSignal_SignalTriggersCleanup verifies that when a signal
// is received, rootCancel is called and stdin is closed to unblock the server.
// This is the core of the H7 fix: without signal handling, SIGINT kills the
// process immediately and all deferred cleanup is skipped.
func TestWaitForServerOrSignal_SignalTriggersCleanup(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	stdin := newMockCloser()

	serverDone := make(chan error, 1)
	sigCh := make(chan os.Signal, 1)

	// Simulate a server blocked on stdin (like ServeStdio): it returns only when
	// stdin is closed. Modelled with a channel instead of "sleep 50ms and hope
	// the signal arrived first".
	go func() {
		<-stdin.done
		serverDone <- nil
	}()

	// The signal is already pending, so the ordering the test cares about (signal
	// -> close stdin -> server unblocks) is the only possible one.
	sigCh <- os.Interrupt

	err := WaitForServerOrSignal(serverDone, sigCh, cancel, stdin)
	if err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}

	// Verify rootCancel was called (context should be cancelled).
	if ctx.Err() == nil {
		t.Fatal("rootCancel was not called — context is not cancelled after signal")
	}

	// Verify stdin was closed.
	if !stdin.closed {
		t.Fatal("stdin was not closed — server would remain blocked on stdin read")
	}
}

// TestWaitForServerOrSignal_ServerFinishesFirst verifies that when the server
// finishes before any signal, the function returns the server's error without
// calling rootCancel or closing stdin.
func TestWaitForServerOrSignal_ServerFinishesFirst(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stdin := &mockCloser{}

	serverDone := make(chan error, 1)
	sigCh := make(chan os.Signal, 1)

	// Server finishes immediately with no error.
	serverDone <- nil

	err := WaitForServerOrSignal(serverDone, sigCh, cancel, stdin)
	if err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}

	// rootCancel should NOT have been called (no signal).
	if ctx.Err() != nil {
		t.Fatal("rootCancel should not be called when server finishes first")
	}

	// stdin should NOT have been closed.
	if stdin.closed {
		t.Fatal("stdin should not be closed when server finishes first")
	}
}

// TestWaitForServerOrSignal_ServerErrorPropagates verifies that server errors
// are propagated to the caller.
func TestWaitForServerOrSignal_ServerErrorPropagates(t *testing.T) {
	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	stdin := &mockCloser{}

	serverDone := make(chan error, 1)
	sigCh := make(chan os.Signal, 1)

	serverDone <- io.ErrClosedPipe

	err := WaitForServerOrSignal(serverDone, sigCh, cancel, stdin)
	if err == nil {
		t.Fatal("expected error to be propagated, got nil")
	}
}
