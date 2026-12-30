package sessionbudget

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
)

// The ledger exists because the engine reserved turns while the pool spends requests.
// These tests pin the three properties that make it worth having: the floor actually
// refuses, the wake is exempt from the floor (or it would lock itself out), and one
// Snapshot is internally consistent — the last one is the M4b criterion, so it is
// asserted rather than assumed.

func TestAcquire_CountsPerRole(t *testing.T) {
	l := New(60)
	if err := l.Acquire("chat_harness", false); err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	if err := l.Acquire("role_step", false); err != nil {
		t.Fatalf("second acquire: %v", err)
	}
	s := l.Snapshot()
	if s.Used != 2 || s.ByRole["chat_harness"] != 1 || s.ByRole["role_step"] != 1 {
		t.Fatalf("used=%d byRole=%v", s.Used, s.ByRole)
	}
}

// The floor boundary, exactly: the request that would cross it is refused, the one
// before it is allowed.
func TestAcquire_RefusesAtTheFloor(t *testing.T) {
	l := New(60)
	l.Arm(8)
	for i := 0; i < 52; i++ { // 60 - 8 = 52 usable for non-wake
		if err := l.Acquire("role_step", false); err != nil {
			t.Fatalf("request %d refused too early: %v", i, err)
		}
	}
	if err := l.Acquire("role_step", false); !errors.Is(err, ErrWakeFloor) {
		t.Fatalf("the 53rd request = %v, want ErrWakeFloor", err)
	}
	if s := l.Snapshot(); s.FloorRefusals != 1 || s.Used != 52 {
		t.Fatalf("after refusal: used=%d refusals=%d — a refused request must not be counted",
			s.Used, s.FloorRefusals)
	}
}

// A wake request ignores the floor: otherwise the reserve it protects could never be
// spent, and the wake would deadlock against the rule meant to help it.
func TestAcquire_WakeIsExemptFromTheFloor(t *testing.T) {
	l := New(60)
	l.Arm(8)
	for i := 0; i < 52; i++ {
		_ = l.Acquire("role_step", false)
	}
	if err := l.Acquire("chat_harness", false); !errors.Is(err, ErrWakeFloor) {
		t.Fatal("setup: non-wake should be refused at the floor")
	}
	if err := l.Acquire("chat_harness", true); err != nil {
		t.Fatalf("wake was refused by the floor: %v", err)
	}
	// But the wake is still bounded by the total.
	for {
		if err := l.Acquire("chat_harness", true); err != nil {
			if !errors.Is(err, ErrExhausted) {
				t.Fatalf("wake at the ceiling = %v, want ErrExhausted", err)
			}
			break
		}
	}
}

// Before the first delegation there is no hand-off to protect: floor 0, behaviour
// unchanged.
func TestArm_BeforeDelegationThereIsNoFloor(t *testing.T) {
	l := New(60)
	if s := l.Snapshot(); s.WakeFloor != 0 {
		t.Fatalf("fresh ledger has floor %d", s.WakeFloor)
	}
	for i := 0; i < 60; i++ {
		if err := l.Acquire("chat_harness", false); err != nil {
			t.Fatalf("request %d refused with no floor armed: %v", i, err)
		}
	}
}

// Arm is idempotent and never lowers an existing floor: re-arming on every delegation
// would let a second delegation shrink the reserve the first one established.
func TestArm_DoesNotShrinkAnExistingFloor(t *testing.T) {
	l := New(60)
	l.Arm(8)
	l.Arm(2)
	if s := l.Snapshot(); s.WakeFloor != 8 {
		t.Fatalf("floor = %d, want 8 (Arm must not shrink)", s.WakeFloor)
	}
}

// M4b: the reading a verifier compares must come from ONE computation.
//
// This is the criterion the earlier acceptance run could not rely on: used came from one
// source and remaining from another, so "53 + 8 = 61" against a ceiling of 60 looked like
// an off-by-one when it was two books. Asserting the identity here is what makes the
// later A/B judgement meaningful.
func TestSnapshot_UsedPlusRemainingEqualsTotal(t *testing.T) {
	l := New(60)
	l.Arm(8)
	for i := 0; i < 37; i++ {
		_ = l.Acquire("role_step", false)
	}
	s := l.Snapshot()
	if s.Used+s.Remaining != s.Total {
		t.Fatalf("used(%d) + remaining(%d) = %d, want total %d: M4b would read a divergence "+
			"that is not there", s.Used, s.Remaining, s.Used+s.Remaining, s.Total)
	}
	if s.Remaining != 23 {
		t.Fatalf("remaining = %d, want 23", s.Remaining)
	}
}

// Overshoot: remaining is clamped at 0, so the identity deliberately breaks — and the
// test says so, because a verifier must treat "used > total" as its own finding rather
// than as a rounding error.
func TestSnapshot_OvershootClampsRemainingAndBreaksTheIdentity(t *testing.T) {
	l := New(2)
	l.Arm(0)
	for i := 0; i < 2; i++ {
		_ = l.Acquire("role_step", false)
	}
	// Wake requests are only bounded by the total, so this one is refused...
	if err := l.Acquire("role_step", true); !errors.Is(err, ErrExhausted) {
		t.Fatalf("expected ErrExhausted, got %v", err)
	}
	s := l.Snapshot()
	if s.Used != 2 || s.Remaining != 0 || s.Used+s.Remaining != s.Total {
		t.Fatalf("used=%d remaining=%d total=%d", s.Used, s.Remaining, s.Total)
	}
}

// An inert ledger (total 0) must not impose a limit: callers that never declared a bound
// keep their old behaviour.
func TestNew_ZeroTotalIsInert(t *testing.T) {
	l := New(0)
	for i := 0; i < 100; i++ {
		if err := l.Acquire("role_step", false); err != nil {
			t.Fatalf("inert ledger refused request %d: %v", i, err)
		}
	}
	if s := l.Snapshot(); s.Used != 0 {
		t.Fatalf("inert ledger counted %d", s.Used)
	}
}

// Concurrent Acquire must never overshoot: several tasks and turns of one session can be
// in flight, and the entire point of a shared pool is that the sum is respected.
func TestAcquire_ConcurrentDoesNotOvershoot(t *testing.T) {
	l := New(50)
	l.Arm(5)
	var granted atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := l.Acquire("role_step", false); err == nil {
				granted.Add(1)
			}
		}()
	}
	wg.Wait()
	if got := granted.Load(); got != 45 {
		t.Fatalf("granted %d, want exactly 45 (50 - 5 floor)", got)
	}
	if s := l.Snapshot(); s.Used != 45 {
		t.Fatalf("snapshot used %d, want 45", s.Used)
	}
}

func TestContext_CarriesLedgerAndWakeFlag(t *testing.T) {
	l := New(10)
	ctx := With(context.Background(), l, true, RoleChatHarness)
	got, ok := From(ctx)
	if !ok || got != l {
		t.Fatal("ledger not carried")
	}
	if !IsWake(ctx) {
		t.Fatal("wake flag not carried")
	}
	if Role(ctx) != RoleChatHarness {
		t.Fatalf("role = %q, want %q", Role(ctx), RoleChatHarness)
	}
	if _, ok := From(context.Background()); ok {
		t.Fatal("a bare context must not carry a ledger")
	}
	// nil ledger + not wake = no-op, so callers can pass through unconditionally.
	if _, ok := From(With(context.Background(), nil, false, "")); ok {
		t.Fatal("nil ledger should not create a value")
	}
}

func TestRegistry_RegisterForget(t *testing.T) {
	ResetRegistry()
	l := Register("s1", 60)
	got, ok := For("s1")
	if !ok || got != l {
		t.Fatal("registry did not return the registered ledger")
	}
	Forget("s1")
	if _, ok := For("s1"); ok {
		t.Fatal("Forget left the ledger behind; a recycled session id would inherit its spend")
	}
	if _, ok := For(""); ok {
		t.Fatal("empty id must never resolve")
	}
}
