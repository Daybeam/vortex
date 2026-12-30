package core

import (
	"fmt"

	"github.com/daybeam/vortex/pkg/observability"
	"github.com/daybeam/vortex/schemas"
	"github.com/daybeam/vortex/store"
)

// #19 (eval §8.42): Write reflection gate. MCP tools that modify
// external state (cancel_*, update_*, create_*, etc.) require a
// _reason argument. The purpose is to nudge the model to reflect
// on the current situation before writing: "What is the state?
// Should I change strategy? Is this call necessary?"
// If _reason is provided, the call proceeds — the model reflected
// and decided to act. If not, the reflection prompt is returned.
// StagedWorkspace provides rollback for file operations; this gate
// provides accountability for MCP operations that can't be rolled back.
//
// Returns handled=true when the call must NOT execute (the hard-block path).
// The advisory path mutates interaction and returns false: the call proceeds,
// and the nudge rides along in the tool result the caller appends.
//
// Split out of processToolCalls (function size ratchet): it is the one branch
// in that loop whose job is a policy decision plus a message, not an execution.
func (s *Spawner) applyWriteReasonGate(call schemas.ToolCall, reason, mcpID, taskID, stepID string, state *toolExecState, interaction *store.ToolInteraction) bool {
	if !IsWriteMCPTool(call.Name) || reason != ToolCallReasonLLMInitiated {
		return false
	}
	// 🔴 audit DEAD-CODE (2026-10-04): the branch below could never
	// fire. Reason was already consumed at :1151-1154, which does
	// `delete(call.Arguments, "_reason")`; the type assertion here
	// re-reads the SAME (now deleted) key, so hasReason was always
	// false and EventWriteAuthAllowed was never emitted. The gate
	// actually worked via the `reason` copy on the outer condition.
	// Kept (not deleted) so the two paths can be distinguished again
	// once the reason is captured before deletion.
	if writeReason, hasReason := call.Arguments["_reason"].(string); hasReason && writeReason != "" {
		// Model reflected and provided a reason — allow the write.
		s.logger.Log("EventWriteAuthAllowed", taskID, stepID, map[string]any{
			"tool":   call.Name,
			"mcp":    mcpID,
			"reason": writeReason,
		})
	} else {
		// 2026-10-04 (eval §8.51.4-§8.51.7, four prompt rounds measured):
		//
		// R1 prose + fragmentary example — model complied 18 times, all
		//    rejected; it pasted the fragment into another argument's
		//    VALUE with full-width quotes: {"reservation_id": "XEHM4B””, “_reason": "}
		// R2 full example + two WRONG counter-examples — quotes fixed,
		//    but it copied a counter-example: {"reservation_id": "XEHM4B", "}
		// R3 ONE example, no counter-examples — full-width quotes came BACK,
		//    so the counter-examples were never the cause.
		//
		// R4 (this one) — prompt, don't gate. The block comment above
		// states the purpose is to NUDGE reflection ("What is the
		// state? Should I change strategy? Is this call necessary?").
		// It is not an authorization check — the engine has no way to
		// know whether the customer consented. Three prompt rounds
		// failed to make a 4B model satisfy the format, and the cost
		// of continuing to block is that the write NEVER happens
		// (airline task 7: Write Actions 0/3 across all four arms).
		// So: keep the nudge in the tool result, record the intent,
		// and let the call proceed. Guidance preserved, veto removed.
		// Set system.require_write_reason=true to restore hard blocking (that path emits EventWriteAuthBlocked).
		//
		// A3 (eval FINDINGS.md §A3, 2026-10-22): the R4 comment promised
		// "keep the nudge in the tool result", but the append lived only in
		// the hard-block branch — with require_write_reason=false the nudge
		// went to state.trace (never model-visible) and the model saw only
		// the bare result; v20 logged 15 EventWriteAuthNudged firing into
		// the void. The advisory nudge is now appended to toolResults ahead
		// of the real result (the execution paths below append theirs after).
		// The "do NOT repeat" wording is load-bearing: the call has already
		// been dispatched, and a small model that reads the warning as a
		// complaint would otherwise re-issue the same write (double
		// cancel_/update_). The early trace append also moved into the
		// hard-block branch: it double-booked the advisory path (one call,
		// two trace entries) and recorded the advisory text on the
		// hard-block path, where the model actually saw AUTHORIZATION REQUIRED.
		nudge := fmt.Sprintf(
			"[%s] This call changes external state. Before you rely on the result below, note: "+
				"what is the current state, and is this write necessary? The call is being "+
				"executed without a `_reason`; once the result below arrives, do NOT repeat "+
				"this call — only reflect on whether further writes are needed.",
			call.Name)
		if s.registry != nil && s.registry.System.RequireWriteReason {
			observability.GetGlobalMetrics().Inc("orchestrator.auth.write_blocked", 1)
			s.logger.Log("EventWriteAuthBlocked", taskID, stepID, map[string]any{
				"tool": call.Name,
				"mcp":  mcpID,
			})
			nudge = fmt.Sprintf(
				"[%s] AUTHORIZATION REQUIRED — this call changes external state.\n"+
					"Add a top-level key named \"_reason\" whose value is one short sentence.\n"+
					"Call it again with this exact shape:\n"+
					"  {\"reservation_id\": \"<the id>\", \"_reason\": \"<why this write is correct>\"}",
				call.Name)
			interaction.Result = nudge
			state.trace = append(state.trace, *interaction)
			env := s.processor.Wrap(call.Name, nudge, "error", "orchestrator", reason)
			state.toolResults = append(state.toolResults, env.ToMarkdown(call.Name))
			return true
		}
		interaction.Result = nudge
		env := s.processor.Wrap(call.Name, nudge, "ok", "orchestrator", reason)
		state.toolResults = append(state.toolResults, env.ToMarkdown(call.Name))
		s.logger.Log("EventWriteAuthNudged", taskID, stepID, map[string]any{
			"tool": call.Name,
			"mcp":  mcpID,
		})
	}

	return false
}
