package api

import (
	"fmt"
	"net/http"

	"github.com/daybeam/vortex/config"
	"github.com/daybeam/vortex/pkg/chat"
	"github.com/daybeam/vortex/providers"
)

// Harness resolution for a chat turn: which provider/model/prompt actually runs
// this message.
//
// Extracted from ProcessMessage (which spanned ~550 lines). The two decisions
// here are independent and each has its own failure modes, so they are now
// separately readable — and separately testable — instead of being 60 lines of
// nested registry locks inside the turn loop.

// resolveModelOverrideHarness builds the harness for req.ModelOverride, or
// returns (nil, nil) when no override applies. A non-nil *ChatResponse is a
// rejection the caller must return as-is.
//
// audit NEW-1/NEW-2: the override is restricted to models already configured in
// the registry. That bounds the provider cache and prevents a cost/privilege
// bypass through an arbitrary model id.
func (h *ChatHandler) resolveModelOverrideHarness(req ChatRequest) (*chat.ChatHarness, *ChatResponse) {
	if req.ModelOverride == "" || req.ModelOverride == h.Harness.Model {
		return nil, nil
	}
	if !h.App.Registry.IsModelConfigured(req.ModelOverride) {
		return nil, &ChatResponse{Error: "model_override rejected: model not configured in registry", StatusCode: http.StatusBadRequest}
	}
	pc := h.App.Registry.ResolveProviderConfig(&config.Role{})
	if pc == nil {
		return nil, &ChatResponse{Error: "model_override failed: no provider config resolved", StatusCode: http.StatusInternalServerError}
	}
	clone := *pc
	clone.Model = req.ModelOverride
	p, perr := providers.Get(&clone, h.App.Registry.ExternalRuntimes)
	if perr != nil {
		return nil, &ChatResponse{Error: fmt.Sprintf("model_override failed: %v", perr), StatusCode: http.StatusInternalServerError}
	}
	return harnessForResolvedProvider(h.Harness, p, req.ModelOverride, nil, clone.MaxContextWindow), nil
}

// resolveRoleHarness picks the role for this turn and returns the harness bound
// to it, plus the effective role id (which the hook gate needs even when no
// role-specific provider exists).
//
// When role_id is empty the session's active role is used, for continuity across
// reconnects. When neither is set (and no model override was requested), the
// front desk role is the default: it is the medium/fast classifier that
// escalates to the planner via delegate_to_orchestrator.
// See docs/completed/2026-10-11/CHAT_GATEWAY_TIERS_DESIGN.md §3.
func (h *ChatHandler) resolveRoleHarness(req ChatRequest, session *chat.ChatSession, base *chat.ChatHarness) (*chat.ChatHarness, string) {
	effectiveRoleID := req.RoleID
	if effectiveRoleID == "" {
		effectiveRoleID = session.GetActiveRoleID()
	}
	if (effectiveRoleID == "" || effectiveRoleID == "default") && req.ModelOverride == "" && h.App.Registry != nil {
		h.App.Registry.Mu.RLock()
		_, frontDeskExists := h.App.Registry.Roles[defaultChatFrontDeskRole]
		h.App.Registry.Mu.RUnlock()
		if frontDeskExists {
			effectiveRoleID = defaultChatFrontDeskRole
		}
	}
	if effectiveRoleID == "" || effectiveRoleID == "default" {
		return base, effectiveRoleID
	}

	// Copy the role out under the lock: the registry may hot-reload while this
	// turn is being assembled.
	h.App.Registry.Mu.RLock()
	rolePtr := h.App.Registry.Roles[effectiveRoleID]
	var role *config.Role
	if rolePtr != nil {
		rc := *rolePtr
		role = &rc
	}
	h.App.Registry.Mu.RUnlock()
	if role == nil {
		return base, effectiveRoleID
	}
	pc := h.App.Registry.ResolveProviderConfig(role)
	if pc == nil {
		return base, effectiveRoleID
	}
	p, err := providers.Get(pc, h.App.Registry.ExternalRuntimes)
	if err != nil {
		return base, effectiveRoleID
	}
	// Only an explicitly requested role is persisted on the session; falling
	// back to it (or to front desk) must not silently rewrite the user's choice.
	if req.RoleID != "" {
		session.SetActiveRoleID(req.RoleID)
	}
	return harnessForResolvedProvider(h.Harness, p, pc.Model, role, pc.MaxContextWindow), effectiveRoleID
}

// injectReferenceMessage handles "reply to an old message": the quoted text is
// inserted as a user block BEFORE the current message, so the model reads it as
// context for the reply rather than as a follow-up turn.
//
// For Telegram, ReplyToContent already comes from the update payload; for web,
// the content is looked up by internal message id on the session tree.
// See CHAT_BRANCHING_AND_QUOTE_DESIGN.md §4 ("inject as a quotation before the
// new message").
func (h *ChatHandler) injectReferenceMessage(req *ChatRequest, session *chat.ChatSession, history []chat.ChatMessage) []chat.ChatMessage {
	if req.ReplyTo != "" && req.ReplyToContent == "" {
		if msg := session.GetMessage(req.ReplyTo); msg != nil {
			req.ReplyToContent = msg.Content
		}
	}
	if req.ReplyToContent == "" {
		return history
	}
	refMsg := chat.ChatMessage{
		Role:    "user",
		Content: "[Referenced message]\n" + req.ReplyToContent,
	}
	// The new user message was already appended to the session, so
	// SnapshotMessages ends with it. Inserting before it also keeps
	// ChatHarness.Run's `query` (last user message = the system-prompt subject)
	// pointed at the user's actual message; appending after it made the system
	// prompt describe the QUOTED text instead.
	if n := len(history); n > 0 && history[n-1].Role == "user" {
		return append(history[:n-1], refMsg, history[n-1])
	}
	return append(history, refMsg)
}
