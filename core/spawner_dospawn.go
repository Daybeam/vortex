package core

import (
	"context"
	"fmt"

	"github.com/daybeam/vortex/core/obs"
	"github.com/daybeam/vortex/schemas"
)

// doSpawn executes one prepared spawn. The phase helpers keep provider retry,
// response observation and tool execution separate while this function retains
// the original turn ordering and terminal-result ownership.
func (s *Spawner) doSpawn(ctx context.Context, req *SpawnRequest) (*SpawnResult, error) {
	prep, earlyResult, err := s.prepareSpawn(ctx, req)
	if err != nil {
		return nil, err
	}
	if earlyResult != nil {
		return earlyResult, nil
	}

	st := newSpawnLoopState(s, prep.userBlocks)
	st.bindings = prep.bindings
	maxTurns := s.calculateMaxTurns(ctx, req, prep.role)
	const maxConsecutiveParseFailures = 3

turnLoop:
	for turn := 0; turn < maxTurns; turn++ {
		if ctx.Err() != nil {
			// E1: persist partial trace so zombie reset can resume with prior
			// turns instead of replaying from zero. Best-effort — see
			// persistTraceOnError doc.
		s.persistTraceOnError(ctx, req, st.trace, st.effectiveProviderID, st.effectiveModelID, prep.role.BaseCapability)
		return spawnResultWithUsage(s.failedOutput(prep.role.BaseCapability, fmt.Sprintf("context cancelled: %v", ctx.Err())), st, req.Hub), nil
		}

		// A1: duplicate calls are suppressed within, but not across, turns.
		turnCtx := NewTurnIdempotencyContext()
		attachments := appendUniqueAttachments(s.resolveContextAttachments(ctx, req.TaskID, req.StepID), st.vdaAttachments)
		if len(attachments) > 0 {
			imgTokens := (&PromptBudgetEnforcer{}).EstimateImageTokens(attachments)
			s.logger.Log("EventImageTokensEstimated", req.TaskID, req.StepID, map[string]any{
				"attachment_count": len(attachments), "estimated_tokens": imgTokens,
			})
		}

		resp, currentPCfg, result, action, err := s.completeSpawnTurn(&ctx, req, prep.role, prep, st, attachments, st.vdaAttachments, turn, maxTurns)
		if result != nil {
			return spawnResultWithUsage(result, st, req.Hub), nil
		}
		if err != nil {
			return nil, spawnErrorWithUsage(err, st.effectiveModelID, st)
		}
		if action == spawnTurnRetry {
			continue turnLoop
		}

		s.observeSpawnResponse(req, st, resp, currentPCfg)
		turnDecisionID := s.captureSpawnDecision(ctx, req, st, resp, turn)
		if result, skip := s.handleSpawnHeartbeat(ctx, req, st, resp, prep.role.BaseCapability, turn); result != nil || skip {
			if result != nil {
				return spawnResultWithUsage(result, st, req.Hub), nil
			}
			continue
		}

		if len(resp.ToolCalls) == 0 {
			// Echo detection stays after heartbeat handling and before acceptance.
			switch st.echoGuard.Check(resp.Text) {
			case EchoHint:
				s.logger.Log("EventOutputStagnationHinted", req.TaskID, req.StepID, map[string]any{
					"turn": turn, "signal": "text",
				})
				st.userBlocks = append(st.userBlocks, schemas.ContentBlock{Text: EchoHintText})
			case EchoKill:
				s.logger.Log(obs.EventStepFailed, req.TaskID, req.StepID, map[string]any{
					"error":      "text_echo: identical response repeated after hint",
					"root_cause": "model_stuck", "signal": "text",
				})
				return spawnResultWithUsage(s.partialEchoOutput(prep.role.BaseCapability,
					"text_echo: identical response repeated after intervention hint", st.trace), st, req.Hub), nil
			}

			turnState := &spawnTurnState{
				consecutiveParseFailures: st.consecutiveParseFailures,
				zeroEffectNudged:         st.zeroEffectNudged, midAbandonNudged: st.midAbandonNudged,
				userBlocks: st.userBlocks, trace: st.trace,
			}
			out := s.completeTurn(ctx, req, prep.role, resp, turnState, turn, maxTurns, turnDecisionID,
				st.effectiveProviderID, st.effectiveModelID, st.decisionIDs, st.statesVisited, maxConsecutiveParseFailures)
			st.consecutiveParseFailures = turnState.consecutiveParseFailures
			st.zeroEffectNudged = turnState.zeroEffectNudged
			st.midAbandonNudged = turnState.midAbandonNudged
			st.userBlocks = turnState.userBlocks
			if out.done {
				return spawnResultWithUsage(out.result, st, req.Hub), nil
			}
			if out.skip {
				continue
			}
		}

		result, err = s.executeSpawnToolTurn(ctx, req, prep.role, prep, st, resp, currentPCfg, turn, maxTurns, turnCtx, turnDecisionID)
		if result != nil || err != nil {
			if result != nil {
				result.Output.Usage = &st.usage
			}
			return result, spawnErrorWithUsage(err, st.effectiveModelID, st)
		}
	}

	// Preserve partial progress for the scheduler's resumable max-turns decision.
	s.persistTraceOnError(ctx, req, st.trace, st.effectiveProviderID, st.effectiveModelID, prep.role.BaseCapability)
	return nil, spawnErrorWithUsage(fmt.Errorf("%s: tool execution loop reached max turns (%d) without a final answer; %d tool interaction(s) executed",
		ErrMaxTurnsExhausted, maxTurns, len(st.trace)), st.effectiveModelID, st)
}
