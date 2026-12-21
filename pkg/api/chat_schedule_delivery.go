package api

import (
	"context"
	"fmt"
	"time"

	"github.com/daybeam/vortex/core"
	"github.com/daybeam/vortex/core/obs"
	"github.com/daybeam/vortex/pkg/chat"
	"github.com/daybeam/vortex/tools"
)

// Scheduled task delivery to a chat session — Phase 2 of
// SCHEDULE_DELIVERY_TARGETS_DESIGN.md.
//
// When a schedule has Deliver.Mode = "session_current", the ScheduleManager
// calls DeliverToSession after the task completes. This starts a wake turn
// in the session that created the schedule, so the model can read the
// artifacts and report the result to the user.
//
// The wake uses reason = "cron:<scheduleID>:<slot>" which:
//   - bypasses the session-level maxFollowUpDepth cap (per-job quota is
//     enforced by Schedule.MaxRuns, not the session depth counter)
//   - avoids dedup collision with regular "task_done" wakes
//
// See SCHEDULE_DELIVERY_TARGETS_DESIGN.md §3 (quota) and §5 (dispatch).

// DeliverToSession implements core.SessionDeliverer. It delivers a finished
// scheduled task's result to the chat session that created the schedule.
func (h *ChatHandler) DeliverToSession(ctx context.Context, sessionID, taskID, scheduleID string, result map[string]any) error {
	if h == nil || h.Harness == nil || h.Store == nil || sessionID == "" || taskID == "" {
		return core.ErrSessionUnavailable
	}
	session := h.Store.Get(sessionID)
	if session == nil {
		return core.ErrSessionMissing
	}
	// A named schedule owner must match exactly. Legacy ownerless schedules may
	// still reach named sessions in local single-operator mode, but never when
	// multi-user isolation is enabled.
	// See docs/completed/2026-11-27/OWNER_ISOLATION_SCHEDULE_SESSION_INBOX.md.
	expectedOwner, _ := result["delivery_owner"].(string)
	sessionOwner := session.GetOwnerID()
	if expectedOwner != "" && sessionOwner != expectedOwner ||
		expectedOwner == "" && tools.OwnerIsolationEnabled(h.App) && sessionOwner != "" {
		return core.ErrSessionMissing
	}

	taskDesc, _ := result["task"].(string)
	if taskDesc == "" {
		taskDesc = taskID
	}
	status, _ := result["status"].(string)
	evType := string(obs.EventTaskFailed)
	if status == "completed" || status == "completed_with_skips" {
		evType = string(obs.EventTaskCompleted)
	}

	outcome := collectTaskOutcome(taskID, taskDesc, evType, result)
	summary := outcome.summary()

	reason := fmt.Sprintf("cron:%s:%s", scheduleID, taskID)

	text := fmt.Sprintf(followUpTriggerFmt, taskID)
	if summary != "" {
		text += "\n\n" + summary
	}

	seed := wakeSeed{
		digest:    wakeArtifactDigest(outcome),
		fallback:  wakeFallbackReport(outcome),
		declared:  outcome.Declared,
		contracts: outcome.Contracts,
		figures:   headlineFigures(outcome.WorkspaceRoot, outcome.Declared, defaultMinSigDigits),
		source:    "wake",
	}

	switch h.startFollowUpTurnWithTriggerSeed(sessionID, taskID, reason, text, seed) {
	case followUpStarted:
		return nil
	case followUpBusy:
		h.enqueueWake(sessionID, pendingWakeEntry{
			taskID:    taskID,
			reason:    reason,
			text:      text,
			digest:    seed.digest,
			fallback:  seed.fallback,
			declared:  seed.declared,
			figures:   seed.figures,
			contracts: seed.contracts,
		})
		return core.ErrSessionBusy
	case followUpSuppressed:
		return nil
	default:
		return core.ErrSessionUnavailable
	}
}

// DeliverToNewSession implements core.NewSessionDeliverer. It creates a new
// chat session owned by the schedule's owner, then starts a wake turn with
// the schedule's Prompt as the trigger text. The new session ID is returned
// so the caller can log it for traceability.
//
// See SCHEDULE_DELIVERY_TARGETS_DESIGN.md §1 (session_new) and §6 Phase 3.
func (h *ChatHandler) DeliverToNewSession(ctx context.Context, scheduleID, ownerID, prompt, taskID string, result map[string]any) (string, error) {
	if h == nil || h.Harness == nil || h.Store == nil || taskID == "" {
		return "", core.ErrSessionUnavailable
	}

	// Generate a deterministic-but-unique session ID.
	sessionID := fmt.Sprintf("schedule_%s_%d", scheduleID, time.Now().Unix())

	// Create the session with the schedule's owner.
	session, err := h.Store.GetOrCreateOwned(sessionID, ownerID, ownerID != "", func(s *chat.ChatSession) error {
		return nil
	})
	if err != nil {
		return "", core.ErrSessionUnavailable
	}
	if session == nil {
		return "", core.ErrSessionUnavailable
	}

	// Build the trigger text: prompt + task result summary.
	taskDesc, _ := result["task"].(string)
	if taskDesc == "" {
		taskDesc = taskID
	}
	status, _ := result["status"].(string)
	evType := string(obs.EventTaskFailed)
	if status == "completed" || status == "completed_with_skips" {
		evType = string(obs.EventTaskCompleted)
	}

	outcome := collectTaskOutcome(taskID, taskDesc, evType, result)
	summary := outcome.summary()

	text := prompt
	if summary != "" {
		text += "\n\n" + summary
	}

	reason := fmt.Sprintf("cron:%s:%s", scheduleID, taskID)

	seed := wakeSeed{
		digest:    wakeArtifactDigest(outcome),
		fallback:  wakeFallbackReport(outcome),
		declared:  outcome.Declared,
		contracts: outcome.Contracts,
		figures:   headlineFigures(outcome.WorkspaceRoot, outcome.Declared, defaultMinSigDigits),
		source:    "wake",
	}

	switch h.startFollowUpTurnWithTriggerSeed(sessionID, taskID, reason, text, seed) {
	case followUpStarted:
		return sessionID, nil
	case followUpBusy:
		// A brand-new session should not be busy, but handle it anyway.
		h.enqueueWake(sessionID, pendingWakeEntry{
			taskID:    taskID,
			reason:    reason,
			text:      text,
			digest:    seed.digest,
			fallback:  seed.fallback,
			declared:  seed.declared,
			figures:   seed.figures,
			contracts: seed.contracts,
		})
		return sessionID, core.ErrSessionBusy
	case followUpSuppressed:
		return sessionID, nil
	default:
		return sessionID, core.ErrSessionUnavailable
	}
}
