package chat

import (
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
)

// Budget-tail guard (E2) and per-delegation child turn cap (E3 extension).
//
// E2: harness-bench b274 found many proxy_pool tasks that exhausted the shared
// request pool without writing their declared artifacts. The engine knows its
// own per-turn ceiling (r.maxTurns / currentTurn), so it can warn once when the
// run enters the last slice of its turns and refuse new delegations from that
// point on, steering the model to write its declared artifacts instead.
//
//	VORTEX_BUDGET_TAIL_PCT=N   enter the tail when remaining <= ceil(maxTurns*N/100)
//	                           (1..100; unset/0 = off)
//
// E3 extension: a single delegated child could spend nearly the parent's whole
// remaining turn budget (SubAgentBudgetCap only reserves the wake path). The
// optional child cap bounds what any one delegation may receive.
//
//	VORTEX_DELEG_CHILD_MAX_TURNS=N  clamp the maxTurnsCap passed to each
//	                                delegation (unset/0 = off)
const (
	BudgetTailPctEnv      = "VORTEX_BUDGET_TAIL_PCT"
	DelegChildMaxTurnsEnv = "VORTEX_DELEG_CHILD_MAX_TURNS"
)

func (p *postDelegState) budgetTailSettings() (pct, childMaxTurns int) {
	if p.tailResolved {
		return p.budgetTailPct, p.delegChildMaxTurns
	}
	p.tailResolved = true
	p.budgetTailPct = parseBudgetTailPct(BudgetTailPctEnv)
	p.delegChildMaxTurns = parseDelegChildMaxTurns(DelegChildMaxTurnsEnv)
	if p.budgetTailPct > 0 {
		log.Printf("[budget-tail] pct=%d", p.budgetTailPct)
	}
	if p.delegChildMaxTurns > 0 {
		log.Printf("[deleg-child-cap] max_turns=%d", p.delegChildMaxTurns)
	}
	return p.budgetTailPct, p.delegChildMaxTurns
}

func parseBudgetTailPct(name string) int {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return 0
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 || n > 100 {
		log.Printf("[budget-tail] %s=%q is not an integer in 1..100; treating as off", name, raw)
		return 0
	}
	return n
}

func parseDelegChildMaxTurns(name string) int {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return 0
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		log.Printf("[deleg-child-cap] %s=%q is not a non-negative integer; treating as off", name, raw)
		return 0
	}
	return n
}

// budgetTailRemaining counts the turns left in this run, including the current
// one (currentTurn is 1-based; see chatRun.execute).
func budgetTailRemaining(maxTurns, currentTurn int) int {
	if maxTurns <= 0 {
		maxTurns = DefaultMaxTurns
	}
	if currentTurn < 1 {
		currentTurn = 1
	}
	rem := maxTurns - (currentTurn - 1)
	if rem < 0 {
		rem = 0
	}
	return rem
}

func budgetTailThreshold(maxTurns, pct int) int {
	if maxTurns <= 0 {
		maxTurns = DefaultMaxTurns
	}
	if pct <= 0 {
		return 0
	}
	t := (maxTurns*pct + 99) / 100
	if t < 1 {
		t = 1
	}
	return t
}

func (h *ChatHarness) budgetTailActive(maxTurns, currentTurn int) bool {
	pct, _ := h.pd.budgetTailSettings()
	if pct <= 0 {
		return false
	}
	return budgetTailRemaining(maxTurns, currentTurn) <= budgetTailThreshold(maxTurns, pct)
}

func (h *ChatHarness) delegChildMaxTurns() int {
	_, childMax := h.pd.budgetTailSettings()
	return childMax
}

func budgetTailSteerMessage(remaining, maxTurns int, declared []string) string {
	artifacts := "the declared artifacts"
	if len(declared) > 0 {
		artifacts = "the declared artifacts: " + strings.Join(declared, ", ")
	}
	return fmt.Sprintf(
		"[BUDGET TAIL] Only %d of %d turns remain in this run. "+
			"Do not start new delegations or open-ended exploration. "+
			"Write and verify %s now, then finish with a short reply.",
		remaining, maxTurns, artifacts)
}
