package core

import (
	"context"

	"github.com/daybeam/vortex/pkg/sessionbudget"
	"github.com/daybeam/vortex/schemas"
)

// Auxiliary spawn accounting.
//
// A task's request spend has two parts. The step spawns are already accounted —
// SpawnResult.TurnsUsed lands on the step and graphTurnsUsed sums it. The
// *auxiliary* spawns were not: audit / critic / synthesize / rubric / decider /
// task-planner / fold all call Spawner.Spawn directly, so their provider requests
// went into the same pool and appear in no counter. That is the same blind spot
// the chat side had before A2, just smaller: a planner plus a decider plus an
// audit is plausibly 5-10 requests, and the pool is 60.
//
// Every one of these calls already identifies itself by a synthetic StepID
// (`<step>_critic`, `rubric_<step>`, `fold_<node>`), which is exactly what makes
// them distinguishable from step spawns — they are work *for* a step, not the
// step.

// spawnAux runs one auxiliary spawn and attributes its request count to the task.
//
// Exists as a wrapper rather than eight inline calls for the size ratchet
// (verifyExitCriteria and RequestPlanning are both frozen) and because the
// accounting must not drift between the eight sites.
func (s *DirectedEngine) spawnAux(ctx context.Context, req *SpawnRequest) (*SpawnResult, error) {
	// Aux spawns (audit, critic, synthesize, rubric, decider, step-planner, fold) draw on
	// the same pool as the steps but have no step of their own, so they were invisible to
	// every "what did this cost" reader until turns_used covered them. They are invisible
	// to the shared ledger for the same reason unless the ledger is attached here.
	if l := s.sessionLedger(req.TaskID); l != nil {
		ctx = sessionbudget.With(ctx, l, false, sessionbudget.RoleStep)
	}
	res, err := s.spawner.Spawn(ctx, req)
	// Account even on error: a spawn that failed after three turns still spent
	// three requests, and under-reporting is the failure mode being fixed.
	if res != nil {
		s.noteAuxSpawnTurns(req.TaskID, res)
	}
	return res, err
}

// sessionLedger resolves a task id to its conversation's ledger, if any.
//
// Reads the graph under the lock the engine already uses for lookups, because the ledger
// is keyed by SessionID and only the graph knows it. A task with no session (submitted
// outside chat) returns nil, and the caller then behaves exactly as before.
func (s *DirectedEngine) sessionLedger(taskID string) *sessionbudget.Ledger {
	if s == nil || taskID == "" {
		return nil
	}
	s.Mu.RLock()
	sessionID := ""
	if g, ok := s.graphs[taskID]; ok && g != nil {
		sessionID = g.SessionID
	}
	s.Mu.RUnlock()
	if sessionID == "" {
		return nil
	}
	l, _ := sessionbudget.For(sessionID)
	return l
}

// noteAuxSpawnTurns adds an auxiliary spawn's requests to the task.
//
// Written onto the graph, not into a side map, so it travels with the task's
// persisted state and cannot leak when a task is forgotten. Consequence, stated
// rather than hidden: spend that happens BEFORE the graph exists (the initial
// RequestPlanning call) is not attributable and is dropped. It is bounded by the
// planner's own turn cap, and it is not part of what the wake decision needs —
// that decision is about a task that already exists and already delegated.
//
// Idempotent per result via turnsRecorded, the same flag the step path uses, so
// a result handed to both paths is counted once.
func (s *DirectedEngine) noteAuxSpawnTurns(taskID string, res *SpawnResult) {
	if s == nil || res == nil || res.TurnsUsed <= 0 || res.turnsRecorded {
		return
	}
	s.Mu.Lock()
	if g := s.graphs[taskID]; g != nil {
		g.AuxTurnsUsed += res.TurnsUsed
		res.turnsRecorded = true
	}
	s.Mu.Unlock()
}

// auxTurnsUsed reads the task's auxiliary spend. Caller holds at least RLock.
func auxTurnsUsed(g *schemas.TaskGraph) int {
	if g == nil {
		return 0
	}
	return g.AuxTurnsUsed
}
