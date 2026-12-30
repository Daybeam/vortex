package chat

import (
	"sort"
	"strconv"
)

// Request-scoped budget accounting (WAKE_RESERVE_REQUEST_ACCOUNTING_PLAN §P1).
//
// The bug this closes: SubAgentBudgetCap computed
//   cap = maxTurns - currentTurn - reserve
// where currentTurn counts FOREGROUND TURNS only. The pool the run is charged
// against counts outbound provider requests, delegated children included. With
// MaxTurns=60 and reserve=6 the engine believed 44 turns were left while the
// pool was at 0, so the wake turn's first request got HTTP 400
// ("provider request budget exhausted") and the run ended turns=1,
// tool_calls=0, exit=error.
//
// Measured (1761 result.json, pool=60): wake turns that errored had a median of
// 47 role_step requests; wake turns that finished had 9. The two groups barely
// overlap — this is a systematic termination mode, not an edge case.
//
// The fix does NOT guess the proxy's implementation. It takes one honest input
// from the caller — "how many requests has this session already spent"
// (RequestsUsedTotal, reported by the handler from the steps' turns_used) — and
// does the arithmetic in the unit the pool charges. When that input is absent
// (0), every path below falls back to the legacy turn-scoped behavior, so
// nothing changes for callers that do not report usage.

// RequestsRemaining reports the request-scoped view of this run's budget.
//
// remaining counts requests the session may still spend; reserve is the part of
// it the wake turn is entitled to. Both derive from the legacy ceiling when the
// caller reported no usage, which callers detect with h.RequestsUsedTotal > 0.
func (h *ChatHarness) RequestsRemaining() (remaining, reserve int) {
	maxTurns := h.effectiveMaxTurns()
	reserve = h.wakeReserveRequests(maxTurns)
	remaining = maxTurns - h.RequestsUsedTotal
	if remaining < 0 {
		remaining = 0
	}
	return remaining, reserve
}

// effectiveMaxTurns mirrors SubAgentBudgetCap's own defaulting so both scopes
// answer from the same ceiling.
func (h *ChatHarness) effectiveMaxTurns() int {
	if h == nil {
		return DefaultMaxTurns
	}
	if h.MaxTurns > 0 {
		return h.MaxTurns
	}
	return DefaultMaxTurns
}

// wakeReserveRequests resolves the reserve in REQUESTS.
//
// Same knobs as before (WakeReserve, WakeReserveRatio), same defaults (5 /
// 0.10), and the same "take the larger of the two" rule — only the unit is now
// stated: a request, not a turn. Recommended configuration for wake-bearing
// runs is max(8, 10%) (a wake needs at least one request, and 8 was the
// empirical floor for producing artifacts); that is a config choice, not a
// silent default change.
func (h *ChatHarness) wakeReserveRequests(maxTurns int) int {
	// Off switch: a negative knob disables the reserve outright (see
	// wakeReserveDisabled). 0 stays "use the package default".
	if h.wakeReserveDisabled() {
		return 0
	}
	reserve := DefaultWakeReserve
	ratio := DefaultWakeReserveRatio
	if h != nil {
		if h.WakeReserve > 0 {
			reserve = h.WakeReserve
		}
		if h.WakeReserveRatio > 0 {
			ratio = h.WakeReserveRatio
		}
	}
	if maxTurns <= 0 {
		maxTurns = DefaultMaxTurns
	}
	if ratioReserve := int(float64(maxTurns) * ratio); ratioReserve > reserve {
		reserve = ratioReserve
	}
	if reserve < 1 {
		reserve = 1
	}
	return reserve
}

// SubAgentBudgetCapRequests is SubAgentBudgetCap in the pool's unit.
//
// Floored at 1 for the same reason as the turn-scoped version: a delegation that
// has already been decided should not be handed a zero cap, which some callers
// treat as "unlimited". Refusing the delegation is the pre-wake check's job, not
// this function's.
func (h *ChatHarness) SubAgentBudgetCapRequests() int {
	if h == nil {
		return 0
	}
	remaining, reserve := h.RequestsRemaining()
	cap := remaining - reserve
	if cap < 1 {
		cap = 1
	}
	if childMax := h.delegChildMaxTurns(); childMax > 0 && cap > childMax {
		cap = childMax
	}
	return cap
}

// WakeReserveDecision answers "is a wake turn worth starting at all?".
//
// proceed is false only when the caller reported real usage AND that usage has
// already eaten the reserve. With no reported usage there is nothing to judge,
// so the wake proceeds exactly as it did before this change — degrading on a
// zero we cannot distinguish from "unknown" would break every caller that has
// not adopted the accounting yet.
func (h *ChatHarness) WakeReserveDecision() (proceed bool, remaining, reserve int) {
	remaining, reserve = h.RequestsRemaining()
	if h == nil || h.RequestsUsedTotal <= 0 {
		return true, remaining, reserve
	}
	return remaining >= reserve, remaining, reserve
}

// budgetSnapshot is the one place the reported numbers are computed.
//
// Both renderings — the [chat-turn-summary] text and the budget_observation
// event — read from this, because a second copy of the arithmetic is a second
// place to be wrong. The earlier version had exactly that defect: the text
// reported \"total = spent before this run + this run\" next to
// \"remaining = ceiling - spent before this run\", so the two numbers did not
// add up to the ceiling and a reader could not tell 57-of-60 from 47-of-60.
type budgetSnapshot struct {
	// Total is the USED count, despite the name (kept for the event/text format).
	Total     int
	Remaining int
	Reserve   int
	Degraded  int
	Scope     string
	ByRole    map[string]int
	// FloorRefusals is how many non-wake requests the hard floor rejected (P2). Zero on
	// the pre-P2 path, where no floor exists.
	FloorRefusals int
}

// snapshot folds this run's foreground requests into the session's reported
// usage and produces the numbers every consumer sees.
func (h *ChatHarness) snapshot(foregroundRequests int) budgetSnapshot {
	// With a session ledger, all numbers come from ONE Snapshot. That is the M4b
	// criterion, and it is not cosmetic: the earlier report mixed "spent before this
	// run" with "remaining after it", so the two did not add up and a verifier read a
	// divergence that was really two books (§10 of the wake-reserve plan).
	if h.Budget != nil {
		s := h.Budget.Snapshot()
		byRole := make(map[string]int, len(s.ByRole))
		for role, n := range s.ByRole {
			if n > 0 {
				byRole[role] = n
			}
		}
		degraded := 0
		if h.wakeReserveDegraded || s.Degraded {
			degraded = 1
		}
		return budgetSnapshot{
			// Total carries the USED count in this struct (see the field comment below);
			// the ledger's own total is implicit in Used+Remaining.
			Total:         s.Used,
			Remaining:     s.Remaining,
			Reserve:       s.WakeFloor,
			Degraded:      degraded,
			Scope:         "requests",
			ByRole:        byRole,
			FloorRefusals: s.FloorRefusals,
		}
	}
	byRole := map[string]int{}
	for role, n := range h.RequestsByRole {
		if n > 0 {
			byRole[role] = n
		}
	}
	byRole["chat_harness"] += foregroundRequests

	total := h.RequestsUsedTotal + foregroundRequests
	// Remaining is derived from the same total, not from RequestsRemaining():
	// that one answers "can I afford another run" BEFORE the run happened, and
	// mixing the two is what made total and remaining disagree.
	remaining := h.effectiveMaxTurns() - total
	if remaining < 0 {
		remaining = 0
	}
	_, reserve := h.RequestsRemaining()
	degraded := 0
	if h.wakeReserveDegraded {
		degraded = 1
	}
	scope := "harness_turns"
	if h.RequestsUsedTotal > 0 {
		scope = "requests"
	}
	return budgetSnapshot{
		Total: total, Remaining: remaining, Reserve: reserve,
		Degraded: degraded, Scope: scope, ByRole: byRole,
	}
}

// requestUsageObservation renders the summary fields from the snapshot.
//
// by_role is sorted rather than dumped from the map: the line is diffed across
// runs, and Go's map order would make identical runs look different.
func (h *ChatHarness) requestUsageObservation(foregroundRequests int) string {
	s := h.snapshot(foregroundRequests)
	return "requests_used_total=" + strconv.Itoa(s.Total) +
		" requests_by_role=" + renderRoleCounts(s.ByRole) +
		" requests_remaining=" + strconv.Itoa(s.Remaining) +
		" wake_reserve=" + strconv.Itoa(s.Reserve) +
		" wake_reserve_degraded=" + strconv.Itoa(s.Degraded) +
		" wake_floor_refusals=" + strconv.Itoa(s.FloorRefusals) +
		" requests_scope=" + s.Scope
}

func renderRoleCounts(byRole map[string]int) string {
	if len(byRole) == 0 {
		return "na"
	}
	roles := make([]string, 0, len(byRole))
	for role := range byRole {
		roles = append(roles, role)
	}
	sort.Strings(roles)
	out := ""
	for i, role := range roles {
		if i > 0 {
			out += ","
		}
		out += role + ":" + strconv.Itoa(byRole[role])
	}
	return out
}

// LastRunTurns reports how many provider requests the most recent Run spent.
//
// Zero before the first run, and after a run that spent nothing. Read by the
// handler immediately after Run returns, to charge the session's shared request
// pool — Run itself resets its per-run counters on exit, so this value is
// captured at summary time instead.
func (h *ChatHarness) LastRunTurns() int {
	if h == nil {
		return 0
	}
	return h.lastRunTurns
}

// MarkWakeReserveDegraded records that this wake turn started with a reserve it
// cannot honour, so the run summary can say so instead of leaving \"exit=error,
// cause=budget_stop\" as the only trace.
func (h *ChatHarness) MarkWakeReserveDegraded() {
	if h != nil {
		h.wakeReserveDegraded = true
	}
}

// WakeReserveDegraded reports the flag for tests and callers that want it.
func (h *ChatHarness) WakeReserveDegraded() bool {
	return h != nil && h.wakeReserveDegraded
}
