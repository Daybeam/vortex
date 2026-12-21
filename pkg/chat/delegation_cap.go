package chat

import (
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"

	"github.com/daybeam/vortex/schemas"
)

// Delegation caps (E3): a single chat run must not fan out into an unbounded
// number of concurrent delegated tasks.
//
// Measured on harness-bench pool120-cf-r1 (2026-12-19): 207-water-main-isolation-
// recovery made 16 delegate_to_orchestrator calls in one main turn and 141-
// dicom-deidentification-recovery made 13; each call started a sub-task, all
// sub-tasks drew from the same provider pool, and the resulting 16/13 wake
// turns then failed immediately with provider_budget (wake_exit=error). The
// model was not re-delegating in the wake turn — it had queued the whole fan-out
// before any result came back. The fix belongs at the delegation gate, not in
// the pool size: both pool 120 and split 60/60 still ended at score 0.00.
//
// Two independent opt-in caps:
//
//	VORTEX_DELEG_MAX_ACTIVE=N  refuse a new delegation while N tasks from this
//	                           session are still non-terminal (concurrency cap)
//	VORTEX_DELEG_MAX_TOTAL=N   refuse once the session already knows N delegated
//	                           task ids (includes ids seeded into a wake turn)
//
// Both default to 0 = off, like every other behavioural lever in this package:
// a typo or an unset variable must leave the pre-existing behaviour untouched.
const (
	DelegMaxActiveEnv = "VORTEX_DELEG_MAX_ACTIVE"
	DelegMaxTotalEnv  = "VORTEX_DELEG_MAX_TOTAL"
)

// delegationCaps resolves both env knobs once per harness. Invalid values are
// logged and treated as 0 rather than changing behaviour silently.
func (p *postDelegState) delegationCaps() (maxActive, maxTotal int) {
	if p.capResolved {
		return p.maxActiveDeleg, p.maxTotalDeleg
	}
	p.capResolved = true
	p.maxActiveDeleg = parseDelegCapEnv(DelegMaxActiveEnv)
	p.maxTotalDeleg = parseDelegCapEnv(DelegMaxTotalEnv)
	if p.maxActiveDeleg > 0 || p.maxTotalDeleg > 0 {
		log.Printf("[deleg-cap] max_active=%d max_total=%d", p.maxActiveDeleg, p.maxTotalDeleg)
	}
	return p.maxActiveDeleg, p.maxTotalDeleg
}

func parseDelegCapEnv(name string) int {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return 0
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		log.Printf("[deleg-cap] %s=%q is not a non-negative integer; treating as off", name, raw)
		return 0
	}
	return n
}

// activeDelegatedTasks counts tasks this session handed off that are still
// non-terminal. A nil DelegateStatus cannot prove a task finished, so the task
// is counted as active (conservative: never lets a fan-out slip through).
func (h *ChatHarness) activeDelegatedTasks() (int, []string) {
	var ids []string
	for id := range h.pd.taskIDs {
		if h.DelegateStatus == nil || !h.isDelegatedTaskTerminal(id) {
			ids = append(ids, id)
		}
	}
	return len(ids), ids
}

// blocksDelegation enforces the caps before execTool runs. It mirrors the
// poll/lockout guards in beforeToolCall: the model gets a tool result explaining
// the cap and the next step, not an error or a dropped call.
func (h *ChatHarness) blocksDelegation(tc schemas.ToolCall, taskID string,
	emit func(ChatEvent) error, messages *[]ChatMessage) bool {
	if tc.Name != "delegate_to_orchestrator" {
		return false
	}
	if h.budgetTailActive(h.MaxTurns, h.currentTurn) {
		rem := budgetTailRemaining(h.MaxTurns, h.currentTurn)
		maxTurns := h.MaxTurns
		if maxTurns <= 0 {
			maxTurns = DefaultMaxTurns
		}
		reason := fmt.Sprintf("budget_tail %d/%d", rem, maxTurns)
		total := len(h.pd.taskIDs)
		active, activeIDs := h.activeDelegatedTasks()
		h.pd.delegCapped++
		msg := delegationCapMessage(reason, activeIDs, h.pd.taskID)
		log.Printf("[budget-tail] task=%s blocked delegate n=%d reason=%s active=%d total=%d",
			taskID, h.pd.delegCapped, reason, active, total)
		_ = emit(ChatEvent{Type: "delegation_capped", Data: tc.Name, Meta: map[string]any{
			"tool": tc.Name, "reason": reason, "active": active, "total": total, "n": h.pd.delegCapped,
		}})
		_ = emit(ChatEvent{Type: "tool_result", Data: msg, Meta: map[string]any{"tool": tc.Name, "capped": true}})
		*messages = append(*messages, ChatMessage{
			Role:    "tool",
			Content: fmt.Sprintf("[tool %s] result:\n%s", tc.Name, msg),
		})
		return true
	}
	maxActive, maxTotal := h.pd.delegationCaps()
	if maxActive <= 0 && maxTotal <= 0 {
		return false
	}
	total := len(h.pd.taskIDs)
	active, activeIDs := h.activeDelegatedTasks()
	reason := ""
	switch {
	case maxTotal > 0 && total >= maxTotal:
		reason = fmt.Sprintf("total %d/%d", total, maxTotal)
	case maxActive > 0 && active >= maxActive:
		reason = fmt.Sprintf("active %d/%d", active, maxActive)
	default:
		return false
	}
	h.pd.delegCapped++
	msg := delegationCapMessage(reason, activeIDs, h.pd.taskID)
	log.Printf("[deleg-cap] task=%s blocked delegate n=%d reason=%s active=%d total=%d",
		taskID, h.pd.delegCapped, reason, active, total)
	_ = emit(ChatEvent{Type: "delegation_capped", Data: tc.Name, Meta: map[string]any{
		"tool": tc.Name, "reason": reason, "active": active, "total": total, "n": h.pd.delegCapped,
	}})
	_ = emit(ChatEvent{Type: "tool_result", Data: msg, Meta: map[string]any{"tool": tc.Name, "capped": true}})
	*messages = append(*messages, ChatMessage{
		Role:    "tool",
		Content: fmt.Sprintf("[tool %s] result:\n%s", tc.Name, msg),
	})
	return true
}

// delegationCapMessage names the cap that fired and the only useful next moves:
// collect an existing task, write the declared artifacts, or answer. A bare
// denial would just make the model retry delegate_to_orchestrator next turn.
func delegationCapMessage(reason string, activeIDs []string, lastID string) string {
	quoted := lastID
	if len(activeIDs) > 0 {
		quoted = activeIDs[0]
	}
	if quoted == "" {
		quoted = "<task_id>"
	}
	return fmt.Sprintf(
		"[DELEGATION CAPPED: %s] Do not start another delegated task. "+
			"Use orchestrator_task_status(task_id=%q, wait_seconds=20) to collect the task already running, "+
			"write any declared artifacts in the workspace with write_file, and reply to the user. "+
			"This session resumes automatically when the delegated task finishes.\n",
		reason, quoted)
}
