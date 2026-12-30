// Package sessionbudget holds one conversation's shared request pool.
//
// The problem it exists for: the engine reserved TURNS for the wake, while the thing
// that actually runs out is REQUESTS. A delegated sub-agent spends 40–50 provider
// requests that never appeared in the engine's turn accounting, so "44 left" was
// measured on a pool that was already empty. Circular accounting cannot fix that; the
// count has to happen where the request is made, against a ledger the whole session
// shares.
//
// Deliberately outside the ring: it depends on nothing but stdlib, so pkg/chat, core,
// providers and pkg/api can all hold a reference without creating an import cycle or
// violating archcheck's Ring 1/Ring 2 direction.
package sessionbudget

import (
	"errors"
	"sync"
)

// ErrWakeFloor is returned when a non-wake request would eat into the reserve kept for
// the wake turn.
//
// Distinct from ErrExhausted on purpose: callers must classify the two differently. A
// floor refusal is the engine protecting its own hand-off and must NOT be reported as
// `provider_budget` (that means the upstream refused, i.e. the proxy is at fault).
var ErrWakeFloor = errors.New("sessionbudget: wake reserve floor reached")

// ErrExhausted is returned when even a wake request would exceed the declared total.
//
// The proxy still enforces the real ceiling; this one exists so the engine stops one
// request early with an accurate reason instead of discovering it from a 400.
var ErrExhausted = errors.New("sessionbudget: pool exhausted")

// Ledger is one session's pool. Safe for concurrent use: a session can have several
// tasks and turns in flight.
type Ledger struct {
	mu            sync.Mutex
	total         int
	usedByRole    map[string]int
	wakeFloor     int
	floorRefusals int
}

// New creates a ledger with a declared total. total <= 0 makes the ledger inert
// (Acquire always succeeds and counts nothing) so a caller with no declared bound keeps
// its old behaviour instead of acquiring a phantom limit.
func New(total int) *Ledger {
	return &Ledger{total: total, usedByRole: make(map[string]int)}
}

// Total reports the declared ceiling (0 = inert).
func (l *Ledger) Total() int {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.total
}

// Acquire reserves one request, or refuses it.
//
// role is the accounting bucket the harness proxy uses ("chat_harness" for the front
// desk, "role_step" for anything a spawner sends) so the two ledgers can be compared.
// wake marks the wake turn, which is exempt from the floor — otherwise the reserve it is
// meant to protect could never be spent, and the turn would deadlock against itself.
func (l *Ledger) Acquire(role string, wake bool) error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.total <= 0 {
		return nil
	}
	used := l.used()
	if wake {
		// A wake request is bounded only by the total. The proxy's 400 remains the real
		// backstop; this refusal just makes the last request explicit.
		if used+1 > l.total {
			return ErrExhausted
		}
	} else if used+1 > l.total-l.wakeFloor {
		l.floorRefusals++
		return ErrWakeFloor
	}
	if role == "" {
		role = "unknown"
	}
	l.usedByRole[role]++
	return nil
}

// Arm installs the wake floor. Called on the session's first delegation: before that
// there is no hand-off to protect, so the floor is 0 and behaviour is exactly as before.
func (l *Ledger) Arm(floor int) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if floor < 0 {
		floor = 0
	}
	if l.wakeFloor == 0 {
		l.wakeFloor = floor
	}
}

// Snapshot is the one place the numbers are read from.
//
// Used and Remaining are produced by the SAME arithmetic, which is the whole point: the
// earlier report mixed "spent before this run" with "remaining after this run" and the
// two did not add up, so a reader could not tell 57-of-60 from 47-of-60. Any consumer
// that needs both must take them from one Snapshot, never from two calls.
type Snapshot struct {
	Total         int
	Used          int
	Remaining     int
	WakeFloor     int
	FloorRefusals int
	Degraded      bool
	ByRole        map[string]int
}

// Snapshot returns a consistent reading.
func (l *Ledger) Snapshot() Snapshot {
	if l == nil {
		return Snapshot{}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	used := l.used()
	remaining := l.total - used
	if remaining < 0 {
		remaining = 0
	}
	byRole := make(map[string]int, len(l.usedByRole))
	for k, v := range l.usedByRole {
		byRole[k] = v
	}
	return Snapshot{
		Total:         l.total,
		Used:          used,
		Remaining:     remaining,
		WakeFloor:     l.wakeFloor,
		FloorRefusals: l.floorRefusals,
		Degraded:      l.wakeFloor > 0 && remaining < l.wakeFloor,
		ByRole:        byRole,
	}
}

// used is the sum of the buckets. Caller holds the lock.
func (l *Ledger) used() int {
	n := 0
	for _, v := range l.usedByRole {
		n += v
	}
	return n
}

// ─── process-wide registry ─────────────────────────────────────────────────

// The registry exists because the ledger has to be reachable from three places that
// cannot pass each other pointers: the chat handler creates it, a step spawn deep in
// core looks it up from the task graph's SessionID, and an aux spawn does the same. A
// context could not bridge that gap — the graph is built before the context exists.
var registry sync.Map // sessionID -> *Ledger

// Register creates (or replaces) the ledger for a session.
func Register(sessionID string, total int) *Ledger {
	if sessionID == "" {
		return nil
	}
	l := New(total)
	registry.Store(sessionID, l)
	return l
}

// For returns the session's ledger, if one was registered.
func For(sessionID string) (*Ledger, bool) {
	if sessionID == "" {
		return nil, false
	}
	v, ok := registry.Load(sessionID)
	if !ok {
		return nil, false
	}
	l, _ := v.(*Ledger)
	return l, l != nil
}

// Forget drops the ledger when the session is cleared, so a recycled id cannot inherit
// another conversation's spend.
func Forget(sessionID string) {
	if sessionID == "" {
		return
	}
	registry.Delete(sessionID)
}

// ResetRegistry clears every ledger. For testing only.
func ResetRegistry() {
	registry.Range(func(k, _ any) bool {
		registry.Delete(k)
		return true
	})
}
