package api

import (
	"encoding/json"
	"log"

	"github.com/daybeam/vortex/pkg/chat"
	"github.com/daybeam/vortex/pkg/sessionbudget"
)

// Session request accounting for wake turns.
//
// WAKE_RESERVE_REQUEST_ACCOUNTING_PLAN §1: the engine reserves wake *turns* and
// the pool is charged per *request*. The two diverge by exactly the delegated
// children's spend, which measured 40-50 requests on the runs that died versus
// 9 on the runs that finished. The number needed to close the gap already
// exists in the engine — schemas.Step.TurnsUsed, exposed as "turns_used" in the
// full status view — it was simply never read by the side that decides whether
// a wake is affordable.
//
// Read it at wake time rather than maintaining a second ledger: the graph is
// the authority on what a task spent, and a cache could disagree with it after
// a retry, a resume, or an out-of-process ownership handover.

// delegatedTurnsUsed sums the provider requests every task this session handed
// off has spent so far.
//
// Best-effort by design: a status read that fails, or a task whose graph is
// gone, contributes 0 and the caller keeps the legacy (uninformed) wake
// behavior. Refusing a wake because a status read failed would be worse than
// the bug being fixed.
func (h *ChatHandler) delegatedTurnsUsed(sessionID string) int {
	if h == nil || h.Harness == nil || h.Harness.DelegateStatus == nil {
		return 0
	}
	ids := h.delegatedTasksFor(sessionID)
	if len(ids) == 0 {
		return 0
	}
	total := 0
	for _, id := range ids {
		st, ok := h.Harness.DelegateStatus(id, 0)
		if !ok || st == nil {
			continue
		}
		total += statusTurnsUsed(st["turns_used"])
	}
	return total
}

// statusTurnsUsed normalizes the JSON-decoded number. A map that travelled
// through encoding/json carries float64, an in-memory one carries int, and the
// persisted-and-reloaded path can carry json.Number — all three reach here.
func statusTurnsUsed(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return int(i)
		}
	}
	return 0
}

// ─── session request ledger (P2) ───────────────────────────────────────────
//
// One pool per conversation, shared by the front desk and every delegated step. The
// numbers used to come from two places (turns at spawn end vs requests at the proxy),
// which is why "44 left" was measured on an empty pool.

// ensureSessionLedger returns the session's ledger, creating it with the chat pool size
// on first use.
func (h *ChatHandler) ensureSessionLedger(sessionID string) *sessionbudget.Ledger {
	if h == nil || sessionID == "" {
		return nil
	}
	if l, ok := sessionbudget.For(sessionID); ok {
		return l
	}
	total := chat.DefaultMaxTurns
	if h.Harness != nil && h.Harness.MaxTurns > 0 {
		total = h.Harness.MaxTurns
	}
	return sessionbudget.Register(sessionID, total)
}

// armWakeFloor installs the reserve on a session that has just delegated.
//
// Idempotent and never shrinking (the ledger enforces that): re-arming on every
// delegation must not let a later one shrink the reserve an earlier one established.
func (h *ChatHandler) armWakeFloor(sessionID string) {
	l := h.ensureSessionLedger(sessionID)
	if l == nil {
		return
	}
	floor := h.wakeReserveRequests()
	if floor > 0 {
		l.Arm(floor)
	}
}

// wakeReserveRequests is the reserve in REQUESTS, which is the unit the pool spends.
// Delegated to the harness so the config semantics stay in one place.
func (h *ChatHandler) wakeReserveRequests() int {
	if h.Harness == nil {
		return 0
	}
	_, reserve := h.Harness.RequestsRemaining()
	return reserve
}

// forgetSessionLedger drops the pool when the session is cleared, so a recycled id cannot
// inherit another conversation's spend.
func (h *ChatHandler) forgetSessionLedger(sessionID string) {
	sessionbudget.Forget(sessionID)
}

// attachSessionLedger gives the harness the ledger for this session.
//
// Called per run, not once: the harness may be a per-request copy, and a copy without the
// ledger would charge nothing and read a budget that never moves.
func (h *ChatHandler) attachSessionLedger(sessionID string, harness *chat.ChatHarness) {
	if harness == nil {
		return
	}
	if l := h.ensureSessionLedger(sessionID); l != nil {
		harness.Budget = l
	}
}

// noteSessionRunRequests accumulates the provider requests one chat turn spent
// in the foreground.
//
// Separate from the delegated half on purpose: delegated spend lives in the task
// graph (the authority, survives restarts, survives an out-of-process handover)
// while foreground spend exists nowhere but here. Neither can be derived from
// the other, and a wake decision that sees only one of them is the bug this
// whole change is about — 47 delegated requests looked affordable until the 10
// foreground ones that had already gone out were counted.
func (h *ChatHandler) noteSessionRunRequests(sessionID string, requests int) {
	if h == nil || sessionID == "" || requests <= 0 {
		return
	}
	// Held across the read and the store: sync.Map has no atomic increment, and a
	// lost update here under-counts — the exact direction this ledger exists to
	// stop. Contention is one lock per turn, which is nothing next to the turn.
	h.reqMu.Lock()
	defer h.reqMu.Unlock()
	h.runRequests.Store(sessionID, h.sessionRunRequests(sessionID)+requests)
}

func (h *ChatHandler) sessionRunRequests(sessionID string) int {
	if h == nil || sessionID == "" {
		return 0
	}
	v, ok := h.runRequests.Load(sessionID)
	if !ok {
		return 0
	}
	n, _ := v.(int)
	return n
}

// forgetSessionRunRequests drops the counter when a session is deleted, so a
// recycled id cannot inherit another conversation's spend.
//
// Takes the same lock as the increment: without it, a wake landing at the same
// moment as the delete re-creates the entry for an id that no longer exists.
func (h *ChatHandler) forgetSessionRunRequests(sessionID string) {
	if h == nil || sessionID == "" {
		return
	}
	h.reqMu.Lock()
	defer h.reqMu.Unlock()
	h.runRequests.Delete(sessionID)
}

// applyDelegatedUsage feeds the session's spend into a harness that is about to
// run a wake turn.
//
// Called before SeedDelegatedTasks so the pre-wake check sees the number, and
// before Run so SubAgentBudgetCap sizes any further delegation in requests
// instead of turns.
func (h *ChatHandler) applyDelegatedUsage(sessionID string, harness *chat.ChatHarness) {
	if harness == nil {
		return
	}
	delegated := h.delegatedTurnsUsed(sessionID)
	foreground := h.sessionRunRequests(sessionID)
	used := delegated + foreground
	if used <= 0 {
		return
	}
	harness.RequestsUsedTotal = used
	harness.RequestsByRole = map[string]int{}
	if delegated > 0 {
		harness.RequestsByRole["role_step"] = delegated
	}
	if foreground > 0 {
		harness.RequestsByRole["chat_harness"] = foreground
	}
	log.Printf("[wake-reserve] session=%s requests used=%d (delegated=%d foreground=%d)",
		sessionID, used, delegated, foreground)
}
