// Package testwait provides polling helpers for tests that must observe an
// asynchronous effect.
//
// The alternative — sleeping for "long enough" — is both slower than needed and
// the main source of flaky tests on loaded CI machines: too short and the
// assertion races the goroutine, too long and a suite of them dominates the
// run. Polling converges as soon as the condition holds and still fails with a
// useful message when it never does.
//
// Typical use:
//
//	testwait.For(t, 2*time.Second, func() bool { return len(played) >= 2 }, "two plays")
//
//	testwait.ForOK(time.Second, func() bool { return atomic.LoadInt32(&n) == 1 })
//
//	v := testwait.Value(t, time.Second, func() (int, bool) { return b.Len(), b.Len() > 0 })
package testwait

import (
	"testing"
	"time"
)

// Interval is how often a condition is re-checked. It is short enough to keep
// tests fast and long enough not to spin a core.
const Interval = 2 * time.Millisecond

// DefaultTimeout bounds every helper when the caller has no stronger opinion.
const DefaultTimeout = 5 * time.Second

// For re-checks cond until it reports true or timeout expires, then fails the
// test. The optional msg is used both as the failure label and in the log line,
// so callers should describe the state they were waiting for, not the mechanism.
func For(t testing.TB, timeout time.Duration, cond func() bool, msg ...string) {
	t.Helper()
	if !ForOK(timeout, cond) {
		label := "condition"
		if len(msg) > 0 && msg[0] != "" {
			label = msg[0]
		}
		t.Fatalf("testwait: timed out after %s waiting for %s", timeout, label)
	}
}

// ForDefault is For with DefaultTimeout.
func ForDefault(t testing.TB, cond func() bool, msg ...string) {
	t.Helper()
	For(t, DefaultTimeout, cond, msg...)
}

// ForOK is the non-failing form for callers that want to assert a negative
// outcome (e.g. "never became ready") after the window closes.
func ForOK(timeout time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(Interval)
	}
}

// Value polls cond until it reports ok, then returns its value. It fails the
// test on timeout so callers do not have to handle a zero value.
func Value[T any](t testing.TB, timeout time.Duration, cond func() (T, bool), msg ...string) T {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if v, ok := cond(); ok {
			return v
		}
		if !time.Now().Before(deadline) {
			label := "value"
			if len(msg) > 0 && msg[0] != "" {
				label = msg[0]
			}
			t.Fatalf("testwait: timed out after %s waiting for %s", timeout, label)
		}
		time.Sleep(Interval)
	}
}

// Gone returns true when cond stays true for the whole window — the assertion
// shape for "this must NOT happen", where a single sample would be racy.
func Gone(timeout time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(timeout)
	for {
		if !cond() {
			return false
		}
		if !time.Now().Before(deadline) {
			return true
		}
		time.Sleep(Interval)
	}
}
