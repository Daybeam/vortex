package testwait

import (
	"sync/atomic"
	"testing"
	"time"
)

func TestFor_OK(t *testing.T) {
	var n atomic.Int32
	go func() {
		time.Sleep(10 * time.Millisecond)
		n.Store(7)
	}()
	ForDefault(t, func() bool { return n.Load() == 7 }, "n==7")
}

func TestForOK_TimesOutWithoutFailing(t *testing.T) {
	start := time.Now()
	if ForOK(20*time.Millisecond, func() bool { return false }) {
		t.Fatal("ForOK must report false on timeout")
	}
	if el := time.Since(start); el < 15*time.Millisecond {
		t.Fatalf("ForOK returned too early (%s)", el)
	}
}

func TestValue_ReturnsObservedValue(t *testing.T) {
	var v atomic.Int32
	go func() {
		time.Sleep(5 * time.Millisecond)
		v.Store(42)
	}()
	got := Value(t, time.Second, func() (int, bool) { return int(v.Load()), v.Load() == 42 }, "v==42")
	if got != 42 {
		t.Fatalf("Value returned %d, want 42", got)
	}
}

func TestGone_HoldsForWholeWindow(t *testing.T) {
	var flagged atomic.Bool
	if !Gone(20*time.Millisecond, func() bool { return !flagged.Load() }) {
		t.Fatal("Gone must be true when the condition never trips")
	}
	if Gone(20*time.Millisecond, func() bool { return false }) {
		t.Fatal("Gone must be false when the condition is already false")
	}
	// Tripping mid-window must report false immediately, without waiting.
	start := time.Now()
	go func() {
		time.Sleep(5 * time.Millisecond)
		flagged.Store(true)
	}()
	if Gone(time.Second, func() bool { return !flagged.Load() }) {
		t.Fatal("Gone must be false when the condition trips mid-window")
	}
	if el := time.Since(start); el > 500*time.Millisecond {
		t.Fatalf("Gone kept polling after the trip (%s)", el)
	}
}

func TestFor_FailsWithLabel(t *testing.T) {
	// Recover the Fatalf so this test does not fail the package.
	var fired bool
	fake := &fakeT{TB: t, onFatalf: func() { fired = true }}
	For(fake, 10*time.Millisecond, func() bool { return false }, "never")
	if !fired {
		t.Fatal("For must call Fatalf on timeout")
	}
}

type fakeT struct {
	testing.TB
	onFatalf func()
}

func (f *fakeT) Fatalf(string, ...any) { f.onFatalf() }
func (f *fakeT) Helper()               {}
