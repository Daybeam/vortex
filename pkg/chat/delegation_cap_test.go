package chat

import (
	"strings"
	"testing"
	"time"

	"github.com/daybeam/vortex/schemas"
)

func delegStatus(status string) func(string, time.Duration) (map[string]any, bool) {
	return func(string, time.Duration) (map[string]any, bool) {
		return map[string]any{"status": status}, true
	}
}

func TestDelegationCapsOffByDefault(t *testing.T) {
	t.Setenv(DelegMaxActiveEnv, "")
	t.Setenv(DelegMaxTotalEnv, "")
	h := &ChatHarness{DelegateStatus: delegStatus("running")}
	h.pd.recordDelegation("task-1")
	msgs := []ChatMessage{}
	if h.blocksDelegation(schemas.ToolCall{Name: "delegate_to_orchestrator"}, "run", func(ChatEvent) error { return nil }, &msgs) {
		t.Fatal("unset caps must not block delegation")
	}
	if len(msgs) != 0 {
		t.Fatalf("off cap appended messages: %d", len(msgs))
	}
}

func TestDelegationCapBlocksConcurrentDelegation(t *testing.T) {
	t.Setenv(DelegMaxActiveEnv, "1")
	t.Setenv(DelegMaxTotalEnv, "")
	status := "running"
	h := &ChatHarness{DelegateStatus: func(string, time.Duration) (map[string]any, bool) {
		return map[string]any{"status": status}, true
	}}
	h.pd.recordDelegation("task-1")
	var events []ChatEvent
	msgs := []ChatMessage{}
	blocked := h.blocksDelegation(
		schemas.ToolCall{Name: "delegate_to_orchestrator"},
		"run", func(e ChatEvent) error { events = append(events, e); return nil }, &msgs)
	if !blocked {
		t.Fatal("second delegation must be blocked while task-1 is active")
	}
	if h.pd.delegCapped != 1 {
		t.Fatalf("delegCapped = %d, want 1", h.pd.delegCapped)
	}
	if len(events) < 2 || events[0].Type != "delegation_capped" || events[1].Type != "tool_result" {
		t.Fatalf("events = %+v, want delegation_capped then tool_result", events)
	}
	if len(msgs) != 1 || !strings.Contains(msgs[0].Content, "task-1") || !strings.Contains(msgs[0].Content, "write_file") {
		t.Fatalf("cap message missing task id/next step: %+v", msgs)
	}
	if !strings.Contains(events[0].Meta["reason"].(string), "active 1/1") {
		t.Fatalf("reason = %v, want active 1/1", events[0].Meta["reason"])
	}

	// Once the task is terminal the cap releases.
	status = "completed"
	msgs = nil
	if h.blocksDelegation(schemas.ToolCall{Name: "delegate_to_orchestrator"}, "run",
		func(ChatEvent) error { return nil }, &msgs) {
		t.Fatal("delegation must be allowed once task-1 is terminal")
	}
}

func TestDelegationCapTotalIncludesSeededTasks(t *testing.T) {
	t.Setenv(DelegMaxActiveEnv, "")
	t.Setenv(DelegMaxTotalEnv, "1")
	h := &ChatHarness{DelegateStatus: delegStatus("completed")}
	// A wake turn receives prior task ids through SeedDelegatedTasks; they are
	// terminal (active=0) but still count toward the total cap.
	h.SeedDelegatedTasks([]string{"task-1"})
	msgs := []ChatMessage{}
	if !h.blocksDelegation(schemas.ToolCall{Name: "delegate_to_orchestrator"}, "wake",
		func(ChatEvent) error { return nil }, &msgs) {
		t.Fatal("total cap must include seeded task ids")
	}
	if len(msgs) != 1 || !strings.Contains(msgs[0].Content, "total 1/1") {
		t.Fatalf("message = %+v, want total 1/1", msgs)
	}
}

func TestDelegationCapNilStatusCountsAsActive(t *testing.T) {
	t.Setenv(DelegMaxActiveEnv, "1")
	t.Setenv(DelegMaxTotalEnv, "")
	h := &ChatHarness{}
	h.pd.recordDelegation("task-1")
	msgs := []ChatMessage{}
	if !h.blocksDelegation(schemas.ToolCall{Name: "delegate_to_orchestrator"}, "run",
		func(ChatEvent) error { return nil }, &msgs) {
		t.Fatal("nil DelegateStatus must be conservative and count the task as active")
	}
}

func TestDelegationCapLeavesOtherToolsAlone(t *testing.T) {
	t.Setenv(DelegMaxActiveEnv, "1")
	t.Setenv(DelegMaxTotalEnv, "1")
	h := &ChatHarness{DelegateStatus: delegStatus("running")}
	h.pd.recordDelegation("task-1")
	msgs := []ChatMessage{}
	if h.blocksDelegation(schemas.ToolCall{Name: "write_file"}, "run",
		func(ChatEvent) error { return nil }, &msgs) {
		t.Fatal("cap must only intercept delegate_to_orchestrator")
	}
}

func TestBeforeToolCallRoutesDelegationCap(t *testing.T) {
	t.Setenv(DelegMaxActiveEnv, "1")
	t.Setenv(DelegMaxTotalEnv, "")
	h := &ChatHarness{DelegateStatus: delegStatus("running")}
	h.pd.recordDelegation("task-1")
	var events []ChatEvent
	msgs := []ChatMessage{}
	skipped := h.beforeToolCall(
		schemas.ToolCall{Name: "delegate_to_orchestrator"},
		"run", func(e ChatEvent) error { events = append(events, e); return nil }, &msgs)
	if !skipped {
		t.Fatal("beforeToolCall must skip the capped delegation")
	}
	if len(events) == 0 || events[0].Type != "delegation_capped" {
		t.Fatalf("events = %+v, want delegation_capped", events)
	}
}
