package chat

// The machine-readable half of the turn summary.
//
// [chat-turn-summary] is a log line, and a log line is not an interface: its
// format is not versioned, and where stderr goes is the deployment's decision,
// not ours. The wake-budget plan's acceptance (§5.4) asks that
// requests_used_total / requests_by_role / wake_reserve_degraded be READABLE
// per turn — which, with only a log line, means scraping stderr. Everything on
// the reading side (session.events, SSE, result.json) sees structured events, so
// the same numbers are emitted as one.
//
// Emitted after the terminal event, deliberately: it is a measurement of the run
// that just ended, not a step in it. A live SSE reader stops at the first
// terminal event and will not see this one; the session store records every
// event regardless, which is where the reading side actually looks.

// budgetObservationEvent builds the structured counterpart of the budget fields
// on the summary line.
//
// Values come from the same functions the log line uses, so the two can never
// disagree — a second copy of the arithmetic would be a second place to be
// wrong.
func (r *chatRun) budgetObservationEvent() ChatEvent {
	h := r.h
	snap := h.snapshot(r.stats.turns)
	byRole := make(map[string]any, len(snap.ByRole))
	for role, n := range snap.ByRole {
		byRole[role] = n
	}
	wakeSource := h.WakeSource
	if wakeSource == "" {
		wakeSource = "na"
	}
	return ChatEvent{
		Type: "budget_observation",
		// Data mirrors the summary text so a human reading the event stream sees
		// the same sentence as in the log; Meta is what code reads. Both come
		// from one snapshot, so they cannot drift.
		Data: h.requestUsageObservation(r.stats.turns),
		Meta: map[string]any{
			"task_id":               r.taskID,
			"wake_source":           wakeSource,
			"requests_used_total":   snap.Total,
			"requests_by_role":      byRole,
			"requests_remaining":    snap.Remaining,
			"wake_reserve":          snap.Reserve,
			"wake_reserve_degraded": snap.Degraded,
			"requests_scope":        snap.Scope,
			"max_turns":             h.effectiveMaxTurns(),
			"used_turns":            r.stats.turns,
		},
	}
}

// emitRunSummary writes the log line and then the structured event.
//
// Both, not either: the log line is what humans and the existing reading tools
// already parse, and the event is what the eval side can query without knowing
// our log format. The event is emitted even when the log line's exit reason is
// error — that is exactly the run whose numbers matter.
func (r *chatRun) emitRunSummary(h *ChatHarness, taskID string, err error) {
	r.stats.emitSummary(h, taskID, err, &r.eg, r.contractSteers, r.contractDefectSteers)
	if r.emit == nil {
		return
	}
	if emitErr := r.emit(r.budgetObservationEvent()); emitErr != nil {
		// The consumer is gone (client disconnected, channel closed). The
		// measurement is already on stderr and in the session store from the
		// log path above; do not turn a delivery failure into a run failure.
		return
	}
}
