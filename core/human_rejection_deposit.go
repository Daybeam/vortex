package core

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/daybeam/vortex/schemas"
	"github.com/daybeam/vortex/store"
)

// depositHumanRejection persists a human rejection as an Anti-Pattern
// precedent, closing the Feedback loop described in
// docs/completed/2026-11-24/PROACTIVE_AGENT_ALIGNMENT_PLAN.md §A (LangChain "review is how
// your feedback gets back into memory").
//
// Before this existed, `case "reject"` in applyDecisionChoiceLocked only set
// step.Status=StepFailed + LastError="human_rejected" and the signal ended
// there: no audit entry (LogConfirmation was only called on the approve
// path) and no experience deposit. A rejected tool call is the purest
// Feedback signal the system has — the user saw exactly what the agent was
// about to do and said no — and it was evaporating.
//
// Sources of rejection (all funnel into the same "reject" choice):
//   1. Confirmation-gate tool call rejection (dec.Context["confirmation"],
//      see emitConfirmationDecision) — the user refused a specific MCP tool
//      call with concrete arguments.
//   2. MCP/skill mount approval rejection (approval_required_mounts/skills,
//      see raiseMountApprovalRequired) — the user refused a capability mount.
//   3. MCP elicitation (detectInputRequired normalizes to the same flow).
//
// What is deposited:
//   - With user feedback (dec.Context["feedback"]): the feedback text is the
//     CorrectPattern guidance and the refused call is the AntiPattern.
//   - Without feedback: the refused call itself (tool + args hash) is both
//     the AntiPattern and the trigger; the CorrectPattern is a generic
//     "clarify before executing this pattern again" note. A silent reject
//     still says "don't do this" — it just says less about why.
//
// Anti-rot note: this deposit deliberately does NOT record tool schema
// snapshots. The deposited precedent is keyed by tool name + trigger text;
// when the SCHEMA_FINGERPRINT_EXPERIENCE_ROT plan lands, deposits made here
// inherit fingerprint binding through the same mechanism as other
// anti-patterns (bound_tools + schema_hashes sidecar).
//
// The deposit is asynchronous (goBackground) because this runs inside
// SubmitDecisionWithPayload while s.Mu is held: AntiPatternStore.Upsert
// takes its own locks and may flush to SQLite, which must not happen under
// the engine mutex.
func (s *DirectedEngine) depositHumanRejection(taskID string, step *schemas.Step, dec *schemas.Decision) {
	if s == nil || dec == nil || step == nil {
		return
	}
	if s.expStore == nil {
		return
	}
	concreteES, ok := s.expStore.(*store.ExperienceStore)
	if !ok || concreteES.AntiPatternStore == nil {
		return
	}

	// Snapshot everything the goroutine needs BEFORE unlocking: dec and step
	// are shared mutable state under s.Mu; copying the primitives here makes
	// the closure race-free by construction.
	var (
		stepID      = step.ID
		roleID      = step.RoleID
		decisionID  = dec.ID
		toolName    string
		mcpID       string
		argsHash    string
		template    string
		userFeedback string
		hasConf     bool
	)
	if conf, ok := dec.Context["confirmation"].(map[string]any); ok {
		hasConf = true
		toolName, _ = conf["tool_name"].(string)
		mcpID, _ = conf["mcp_id"].(string)
		argsHash, _ = conf["args_hash"].(string)
		template, _ = conf["template"].(string)
	}
	if fb, ok := dec.Context["feedback"].(string); ok {
		userFeedback = strings.TrimSpace(fb)
	}

	// Mount rejections carry the refused MCP/skill ids instead of a tool call.
	if !hasConf {
		if mounts, ok := dec.Context["approval_required_mounts"].([]string); ok && len(mounts) > 0 {
			mcpID = strings.Join(mounts, ",")
			template = "mount_approval"
			hasConf = true
		} else if skills, ok := dec.Context["approval_required_skills"].([]string); ok && len(skills) > 0 {
			toolName = strings.Join(skills, ",")
			template = "skill_mount_approval"
			hasConf = true
		}
	}

	// No recognizable refusal payload (defensive): still deposit the signal,
	// keyed by decision id, so a reject is never silently lost again.
	intent := step.Task
	if len(intent) > 100 {
		intent = intent[:100]
	}

	antiPattern := fmt.Sprintf("Human rejected tool call: %s (mcp=%s, args_hash=%s)",
		toolName, mcpID, argsHash)
	if !hasConf {
		antiPattern = fmt.Sprintf("Human rejected decision %s (step %s, role %s)",
			decisionID, stepID, roleID)
	}
	correctPattern := "User rejected this call pattern. Ask for confirmation or clarification before attempting this pattern again."
	if userFeedback != "" {
		correctPattern = fmt.Sprintf("User feedback on rejection: %s", userFeedback)
	}

	// Audit FIRST, synchronously, while we still hold the context: the
	// approve side logs "confirmation_approved" with the receipt signature;
	// the reject side previously logged nothing at all. An empty receipt is
	// the documented encoding for a denial (audit_logger.go:93).
	if s.auditLogger != nil {
		_ = s.auditLogger.LogConfirmation("confirmation_rejected", taskID, stepID, decisionID,
			"reject", argsHash, template, "", "")
	}

	s.logger.Log("EventHumanRejectionDeposited", taskID, stepID, map[string]any{
		"decision_id":   decisionID,
		"tool":          toolName,
		"mcp":           mcpID,
		"args_hash":     argsHash,
		"template":      template,
		"has_feedback":  userFeedback != "",
	})

	schemaHashes := s.collectCurrentSchemaFingerprints()
	s.goBackground(func() {
		// audit NEW-L-1: derive from lifecycleCtx so shutdown cancels the
		// deposit. AntiPatternStore.Upsert has its own 10s internal timeout,
		// but the parent context should still be lifecycle-bound.
		// Defensive: lifecycleCtx is nil only in minimal test engines that
		// bypass NewDirectedEngine; fall back to Background to avoid panic.
		parentCtx := s.lifecycleCtx
		if parentCtx == nil {
			parentCtx = context.Background()
		}
		depositCtx, depositCancel := context.WithTimeout(parentCtx, 30*time.Second)
		defer depositCancel()
		concreteES.AntiPatternStore.AutoDepositDecisionRecovery(
			depositCtx,
			intent,
			antiPattern,
			fmt.Sprintf("Task: %s", intent),
			fmt.Sprintf("Human rejection on %s (step %s)", template, stepID),
			correctPattern,
			schemaHashes,
		)
	})
}
