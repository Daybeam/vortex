package chat

import (
	"context"
	"strings"
	"testing"

	"github.com/daybeam/vortex/schemas"
)

func sayCall(text string) func() *schemas.ProviderResponse {
	return func() *schemas.ProviderResponse {
		return &schemas.ProviderResponse{
			Text:      text,
			ToolCalls: []schemas.ToolCall{{Name: "say", Arguments: map[string]any{"text": text}}},
		}
	}
}

func TestBudgetTailOffByDefault(t *testing.T) {
	t.Setenv(BudgetTailPctEnv, "")
	t.Setenv(DelegChildMaxTurnsEnv, "")
	h := &ChatHarness{MaxTurns: 60}
	if h.budgetTailActive(60, 60) {
		t.Fatal("tail guard must be off when VORTEX_BUDGET_TAIL_PCT is unset")
	}
	if got := h.delegChildMaxTurns(); got != 0 {
		t.Fatalf("delegChildMaxTurns() = %d, want 0 when unset", got)
	}
}

func TestBudgetTailThresholdAndActive(t *testing.T) {
	t.Setenv(BudgetTailPctEnv, "15")
	t.Setenv(DelegChildMaxTurnsEnv, "")
	h := &ChatHarness{MaxTurns: 60}
	if got := budgetTailThreshold(60, 15); got != 9 {
		t.Fatalf("threshold(60,15) = %d, want 9", got)
	}
	// currentTurn is 1-based: turn 51 leaves 10 turns (not tail), turn 52 leaves 9 (tail).
	if h.budgetTailActive(60, 51) {
		t.Fatal("turn 51/60 must not be in the tail")
	}
	if !h.budgetTailActive(60, 52) {
		t.Fatal("turn 52/60 must be in the tail")
	}
	if !h.budgetTailActive(60, 60) {
		t.Fatal("turn 60/60 must be in the tail")
	}
}

func TestBudgetTailSteerFiresOnce(t *testing.T) {
	t.Setenv(BudgetTailPctEnv, "30")
	t.Setenv(DelegChildMaxTurnsEnv, "")
	script := []func() *schemas.ProviderResponse{
		sayCall("t1"), sayCall("t2"), sayCall("t3"), sayCall("t4"),
		sayCall("t5"), sayCall("t6"), sayCall("t7"), sayCall("t8"),
		stopWithText(),
	}
	h := &ChatHarness{
		Provider:   &gateProvider{script: script},
		Model:      "mock",
		OutputBase: t.TempDir(),
		MaxTurns:   10, // 30% => tail starts at turn 8 (remaining 3)
	}
	var events []ChatEvent
	if _, err := h.Run(context.Background(), "task-tail", []ChatMessage{{Role: "user", Content: "go"}},
		func(ev ChatEvent) error { events = append(events, ev); return nil }); err != nil {
		t.Fatalf("Run: %v", err)
	}
	steers := 0
	for _, ev := range events {
		if ev.Type == "steer" && strings.Contains(ev.Data, "[BUDGET TAIL]") {
			steers++
		}
	}
	if steers != 1 {
		t.Fatalf("budget-tail steers = %d, want 1", steers)
	}
}

func TestBudgetTailBlocksDelegation(t *testing.T) {
	t.Setenv(BudgetTailPctEnv, "100")
	t.Setenv(DelegChildMaxTurnsEnv, "")
	h := &ChatHarness{MaxTurns: 10}
	h.currentTurn = 1 // remaining 10 <= threshold 10
	var events []ChatEvent
	msgs := []ChatMessage{}
	skipped := h.beforeToolCall(
		schemas.ToolCall{Name: "delegate_to_orchestrator", Arguments: map[string]any{"prompt": "x"}},
		"run", func(ev ChatEvent) error { events = append(events, ev); return nil }, &msgs)
	if !skipped {
		t.Fatal("beforeToolCall must skip delegation inside the budget tail")
	}
	if len(events) == 0 || events[0].Type != "delegation_capped" {
		t.Fatalf("events = %+v, want delegation_capped", events)
	}
	reason, _ := events[0].Meta["reason"].(string)
	if !strings.Contains(reason, "budget_tail") {
		t.Fatalf("reason = %q, want budget_tail", reason)
	}
}

func TestBudgetTailDoesNotBlockDelegationBeforeTail(t *testing.T) {
	t.Setenv(BudgetTailPctEnv, "15")
	t.Setenv(DelegChildMaxTurnsEnv, "")
	h := &ChatHarness{MaxTurns: 60}
	h.currentTurn = 10 // remaining 51 > threshold 9
	msgs := []ChatMessage{}
	if h.beforeToolCall(
		schemas.ToolCall{Name: "delegate_to_orchestrator", Arguments: map[string]any{"prompt": "x"}},
		"run", func(ChatEvent) error { return nil }, &msgs) {
		t.Fatal("delegation must not be blocked before the tail")
	}
}

func TestDelegChildMaxTurnsClampsCap(t *testing.T) {
	t.Setenv(BudgetTailPctEnv, "")
	t.Setenv(DelegChildMaxTurnsEnv, "")
	h := &ChatHarness{MaxTurns: 100}
	h.currentTurn = 10
	if got := h.SubAgentBudgetCap(); got != 80 {
		t.Fatalf("off: SubAgentBudgetCap() = %d, want 80", got)
	}

	t.Setenv(DelegChildMaxTurnsEnv, "4")
	h2 := &ChatHarness{MaxTurns: 100}
	h2.currentTurn = 10
	if got := h2.SubAgentBudgetCap(); got != 4 {
		t.Fatalf("clamped: SubAgentBudgetCap() = %d, want 4", got)
	}
}
