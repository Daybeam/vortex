package core

import "github.com/daybeam/vortex/schemas"

// Per-step provider-request accounting.
//
// Why this exists: the chat harness reserves wake turns by counting ITS OWN
// turns (pkg/chat.SubAgentBudgetCap), but the pool a harness-bench style proxy
// enforces is counted in outbound provider requests. In a delegation the child
// spends 40-50 of them and the parent never saw a number: measured 2026-12-22,
// wake turns that errored out had a median of 47 role_step requests while wake
// turns that finished had 9 (WAKE_RESERVE_REQUEST_ACCOUNTING_PLAN §1).
//
// SpawnResult.TurnsUsed already carried the child's count. It was consumed by
// capProfileStore.RecordOutcome and nothing else, so it died inside the spawner.
// These two helpers put it on the step and let status readers sum it.

// noteSpawnTurns adds one spawn attempt's request count to the step.
//
// Accumulate, never assign: a retried step really did spend both attempts'
// requests, and the pool is charged per request. Overwriting would under-report
// exactly the runs that are already in trouble (RetryCount > 0).
//
// Idempotent per result, via turnsRecorded. The same *SpawnResult reaches
// recordSpawnUsage twice on the success path (executeStep, then
// handleStepSuccess) — the cost side survives that only because it flips
// usageRecorded. Turns need the same guard, and must NOT clear result.TurnsUsed
// the way the cost path does, because spawner_tool_failures.go still feeds that
// number to the capability profile.
//
// Takes s.Mu because callers hold no lock on the step at this point and the
// status view reads the same field under RLock.
func (s *DirectedEngine) noteSpawnTurns(step *schemas.Step, result *SpawnResult) {
	if s == nil || step == nil || result == nil || result.TurnsUsed <= 0 || result.turnsRecorded {
		return
	}
	s.Mu.Lock()
	step.TurnsUsed += result.TurnsUsed
	s.Mu.Unlock()
	result.turnsRecorded = true
}

// graphTurnsUsed sums provider requests actually spent by the task's steps.
//
// Unfinished steps contribute whatever they have already burned
// (CheckpointStep / persistGraph write the running state), so a caller polling a
// live task sees consumption grow instead of jumping from 0 to final.
//
// Auxiliary spawns (audit/critic/decider/planner) are included: they draw on the
// same pool and have no step to be counted on. See scheduler_aux_spawn.go.
func graphTurnsUsed(g *schemas.TaskGraph) int {
	if g == nil {
		return 0
	}
	total := auxTurnsUsed(g)
	for _, st := range g.Steps {
		if st == nil {
			continue
		}
		total += st.TurnsUsed
	}
	return total
}

// attachTurnsUsed publishes the aggregate on the full view only.
//
// Deliberately not inside TaskGraph.ToStatusDictView: that function is frozen by
// the size ratchet at 222 lines, and per-step turns_used is not needed by any
// caller — the wake decision asks "how much has this task spent", once.
// Summary view stays lean (it is polled constantly by the watchdog).
func attachTurnsUsed(into map[string]any, g *schemas.TaskGraph, view string) {
	if into == nil || view != "full" {
		return
	}
	into["turns_used"] = graphTurnsUsed(g)
	// Split so a reader can tell "the steps are expensive" from "the engine's
	// own auxiliary spawns are expensive" — the two have different fixes.
	into["aux_turns_used"] = auxTurnsUsed(g)
}
