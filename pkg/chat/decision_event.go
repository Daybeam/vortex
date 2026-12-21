package chat

// IsDecisionEvent reports whether eventType names a decision the host must
// surface for one-time human input.
//
// Two wire names carry the same payload, and both are accepted:
//   - EvDecisionNeeded ("decision_needed", chat family) — what producers emit
//     today (pkg/api/chat_outbox.go notifyDecisionRequired);
//   - EvDecision ("decision", modality family, Meta={decision_id,options,
//     default}) — the catalog-friendly alias every sink consumes.
//
// P2-8: EvDecision used to have zero consumers. Rather than change the wire
// type (which is what the frontend SSE listener and the outbox dedupe keys
// match on), the consumers now accept both names, so a producer can migrate to
// the modality family without a coordinated frontend release.
//
// See docs/plan/mcp-interaction-slot-design.md §change 5 and
// docs/completed/2026-11-30/CHAT_MODALITY_AND_ACTOR_DESIGN.md §3.
func IsDecisionEvent(eventType string) bool {
	return eventType == EvDecisionNeeded || eventType == EvDecision
}

// DecisionOptions extracts the option list from a decision event's Meta.
// It accepts both the []string producers build and the []any shape a queued
// notice has after a JSON round trip, so a decision keyboard never degrades to
// "no options" just because it travelled through the outbox.
func DecisionOptions(meta map[string]any) []string {
	if meta == nil {
		return nil
	}
	switch v := meta["options"].(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// DecisionDefault returns the event's suggested default choice, if any.
func DecisionDefault(meta map[string]any) string {
	if meta == nil {
		return ""
	}
	if s, ok := meta["default"].(string); ok {
		return s
	}
	return ""
}
