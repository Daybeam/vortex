package api

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"

	"github.com/daybeam/vortex/config"
	"github.com/daybeam/vortex/pkg/chat"
	"github.com/daybeam/vortex/providers"
	"github.com/daybeam/vortex/schemas"
)

// cloneHarnessForRequest builds the per-request copy of a chat harness.
//
// It exists because SendHandler cannot simply do `*src`: ChatHarness carries a
// sync.Mutex (SteerLock), so a struct copy is a vet failure. The workaround was
// an explicit field list, and that list has silently dropped fields three times
// (ReadinessGateSoft, MaxContextWindow, Segments). Most recently DelegateStatus:
// the tool table and the receipt came from two different harnesses, so the tool
// existed while the receipt behaved as if the feature were unwired — an
// end-to-end run showed "next: the result arrives as a task_callback event"
// instead of the follow-up call.
//
// Delegate is deliberately NOT copied: the caller replaces it with a
// session-scoped closure. Everything else must be, and
// TestCloneHarnessForRequest_ListsEveryField keeps the list honest.
// cloneHarnessForRequest returns a per-request copy of the shared harness.
//
// The copy is a pointer for a reason that has nothing to do with style:
// ChatHarness carries a sync.Mutex in SteerLock, and returning it by value is
// exactly what vet's copylocks flags ("return copies lock value"). Callers hold
// the copy and take its address anyway (harness = hCopy), so the pointer is
// what they already wanted.
func cloneHarnessForRequest(src *chat.ChatHarness) *chat.ChatHarness {
	h := chat.ChatHarness{
		Provider:         src.Provider,
		Model:            src.Model,
		Role:             src.Role,
		Archive:          src.Archive,
		MemoryBank:       src.MemoryBank,
		Embed:            src.Embed,
		OutputBase:       src.OutputBase,
		MaxTurns:         src.MaxTurns,
		WakeReserve:      src.WakeReserve,
		WakeReserveRatio: src.WakeReserveRatio,
		// Session-level request accounting travels with the copy: it describes
		// what the session already spent, which is a property of the session,
		// not of the run about to start. wakeReserveDegraded is deliberately NOT
		// carried (see harnessCloneExcluded) — it is a verdict about one wake
		// turn, and leaking last turn's verdict into this one would be a lie.
		RequestsUsedTotal: src.RequestsUsedTotal,
		RequestsByRole:    src.RequestsByRole,
		// The egress seam is installed once on the shared harness at boot and
		// closes over the registry; dropping it on the copy would silently
		// un-sanitize exactly the requests that go through the copy (which is
		// all of them).
		EgressSanitizer:   src.EgressSanitizer,
		MaxOutputTokens:   src.MaxOutputTokens,
		SessionRoot:       src.SessionRoot,
		Sieve:             src.Sieve,
		Memory:            src.Memory,
		Attachments:       src.Attachments,
		ReadinessGateSoft: src.ReadinessGateSoft,
		DelegateStatus:    src.DelegateStatus,
		Segments:          src.Segments,
		MemoryItemTTL:     src.MemoryItemTTL,
		// Repetition counts belong to the conversation, not the request: the tracker
		// keys by sessionID, so sharing the pointer keeps counts across turns.
		PatternCandidates: src.PatternCandidates,
		// The pool is a property of the session, not of the run: a copy without it would
		// charge nothing and read a budget that never moves.
		Budget:            src.Budget,
		MaxContextWindow:  src.MaxContextWindow,
		SkillQuickPath:    src.SkillQuickPath,
		AudioSink:         src.AudioSink,
		SpeechModeEnabled: src.SpeechModeEnabled,
	}
	// projectResolver is unexported, so it cannot be copied field-by-field from
	// this package. Forwarding through the base harness's public ProjectOf
	// keeps the per-request copy resolving the same project space; without it
	// ProjectOf falls back to "default" on the copy and cross-project recall
	// silently degrades to the default scope — compiled fine, behaved wrong.
	// Caught by TestCloneHarnessForRequest_ClassifiesEveryField, which exists
	// precisely because this class of omission is invisible at build time.
	h.SetProjectResolver(src.ProjectOf)
	return &h
}

func harnessForResolvedProvider(src *chat.ChatHarness, p providers.Provider, model string, role *config.Role, maxContextWindow int) *chat.ChatHarness {
	return &chat.ChatHarness{
		Provider:          p,
		Model:             model,
		Role:              role,
		Archive:           src.Archive,
		MemoryBank:        src.MemoryBank,
		Embed:             src.Embed,
		OutputBase:        src.OutputBase,
		Delegate:          src.Delegate,
		DelegateStatus:    src.DelegateStatus,
		MaxTurns:          src.MaxTurns,
		WakeReserve:       src.WakeReserve,
		WakeReserveRatio:  src.WakeReserveRatio,
		MaxOutputTokens:   src.MaxOutputTokens,
		SessionRoot:       src.SessionRoot,
		Sieve:             src.Sieve,
		Memory:            src.Memory,
		ReadinessGateSoft: src.ReadinessGateSoft,
		PatternCandidates: src.PatternCandidates,
		MaxContextWindow:  maxContextWindow,
	}
}

// chatWorkspaceRoot is the workspace root a chat-initiated orchestrator task
// must be submitted with.
//
// It exists because "the workspace" is one concept with five submission paths
// (construction-time Delegate, direct_task, the hook redirect, the per-request
// Delegate, and the MCP tool), and every one of them used to pass "" — so the
// scheduled task's graph carried WorkspaceRoot="", the spawned step agent built
// its SafePathValidator with an empty SessionRoot, and its core tools fell back
// to outputs/<taskID>. A delegated subagent therefore could not see the files
// its parent had just been reading. Returning "" here keeps the legacy
// behaviour for deployments that never configure a workspace root.
func chatWorkspaceRoot(h *chat.ChatHarness) string {
	if h != nil {
		return h.SessionRoot
	}
	return ""
}

// handleDirectTask submits req.Content as a one-step orchestrator task and
// returns the immediate response. The submission runs in a tracked goroutine so
// the caller is not blocked on scheduler persistence.
func (h *ChatHandler) handleDirectTask(req ChatRequest, session *chat.ChatSession, sessionID string, chatIsAdmin bool) ChatResponse {
	h.wg.Add(1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				fmt.Fprintf(os.Stderr, "[chat-handlers] goroutine panic: %v\n%s", r, debug.Stack())
			}
		}()
		defer h.wg.Done()
		session.AddEvent(chat.ChatEvent{Type: "tool_call", Data: "delegate_to_orchestrator", Meta: map[string]any{
			"name":        "delegate_to_orchestrator",
			"args":        req.Content,
			"direct_task": true,
			"role":        req.RoleID,
		}})
		var submitID string
		var err error
		if req.InputDir != "" {
			if err = h.validateSessionOwner(sessionID, req.OwnerID); err != nil {
				session.AddEvent(chat.ChatEvent{Type: "tool_error", Data: err.Error(), Meta: map[string]any{"tool": "delegate_to_orchestrator"}})
				session.AddEvent(chat.ChatEvent{Type: "error", Data: err.Error()})
				return
			}
			wsRoot, _ := filepath.Abs(filepath.Join("outputs", "chat_sessions", sessionID))
			submitID, err = h.App.Scheduler.SubmitWithSessionIR(
				[]schemas.StepInput{{
					ID:               "s1",
					Task:             req.Content,
					RoleID:           req.RoleID,
					InputDir:         req.InputDir,
					SubmitterIsAdmin: chatIsAdmin,
				}},
				nil, nil, nil, "", sessionID, wsRoot, 0, 0, req.OwnerID,
			)
		} else {
			submitID, err = h.submitChatTask([]schemas.StepInput{{
				ID:               "s1",
				Task:             req.Content,
				RoleID:           req.RoleID,
				SubmitterIsAdmin: chatIsAdmin,
			}}, sessionID, req.OwnerID)
		}
		if err != nil {
			session.AddEvent(chat.ChatEvent{Type: "tool_error", Data: err.Error(), Meta: map[string]any{"tool": "delegate_to_orchestrator"}})
			session.AddEvent(chat.ChatEvent{Type: "error", Data: err.Error()})
			return
		}
		result := fmt.Sprintf("Direct task submitted to orchestrator: task %s (role=%s)", submitID, req.RoleID)
		// `task_id`, not `submit_id`: the value is `task_<hex>`, the same
		// identifier the stream already publishes as `meta.task_id` on progress
		// and task_callback. A join key needs one spelling (see chat_handlers.go).
		session.AddEvent(chat.ChatEvent{Type: "tool_result", Data: result, Meta: map[string]any{"tool": "delegate_to_orchestrator", "task_id": submitID}})
		session.AppendMessage(chat.ChatMessage{Role: "assistant", Content: result}, "")
		h.persistSession(session)
		session.AddEvent(chat.ChatEvent{Type: "done"})
	}()
	return ChatResponse{SessionID: sessionID, MessageID: req.MessageID, DirectTask: true}
}
