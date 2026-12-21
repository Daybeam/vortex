package core

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/daybeam/vortex/schemas"
	"github.com/daybeam/vortex/store"
)

// Tool-failure accounting and recovery guidance: what the model is told when a
// tool call fails, how task-level failure counts escalate to a circuit breaker,
// and the best-effort telemetry written on the error path.
//
// Split out of spawner_utils.go (file size ratchet). These functions decide how
// long the engine keeps trying a tool that is clearly not working — a policy that
// is worth reading in one place, apart from prompt assembly and context refs.

// toolFailCircuitBreakerThreshold is the number of failures (step-level or
// task-level, whichever is higher) at which toolFailFeedback switches to the
// circuit-breaker message and the engine treats the failure as deterministic
// rather than generative (E2/E3 fix).
const toolFailCircuitBreakerThreshold = 3

// toolFailFeedback wraps a tool error with recovery guidance for the LLM.
// After 3 consecutive failures, it switches to a circuit-breaker message
// telling the LLM to stop using that tool. Mirrors chat_harness.go's pattern.
// Moved from spawner.go during god-class split.
func toolFailFeedback(toolName, errMsg string, failCount int) string {
	if failCount >= toolFailCircuitBreakerThreshold {
		return fmt.Sprintf(ToolFailRepeatedFmt, toolName, failCount)
	}
	return fmt.Sprintf(ToolFailOnceFmt, toolName, errMsg)
}

// buildSERFRecovery constructs a structured recovery message from SERF error
// metadata. Replaces the pure string concatenation of toolFailFeedback when
// MCP tools return isError:true with SERF-parseable content.
//
// If serf is nil (no SERF metadata found), falls back to the original
// toolFailFeedback behavior.
func buildSERFRecovery(toolName string, serf *SERFError, errMsg string, failCount int) string {
	if failCount >= toolFailCircuitBreakerThreshold {
		return fmt.Sprintf(ToolFailRepeatedFmt, toolName, failCount)
	}

	if serf == nil {
		return fmt.Sprintf(ToolFailOnceFmt, toolName, errMsg)
	}

	var advice string
	switch serf.Category {
	case "INVALID_INPUT":
		advice = "The arguments were invalid. Check the tool's input schema and retry with corrected parameters."
	case "RESOURCE_NOT_FOUND":
		advice = "The requested resource was not found. Verify the resource identifier (e.g. project_id, service_name) and retry, or ask the user to confirm the target."
	case "RESOURCE_EXHAUSTED":
		if serf.RetryAfterMs != nil {
			advice = fmt.Sprintf("Rate limit reached. Wait %dms before retrying. If persistent, switch to an alternative resource.", *serf.RetryAfterMs)
		} else {
			advice = "Rate limit reached. Wait before retrying, or switch to an alternative resource."
		}
	case "PERMISSION_DENIED":
		advice = "Permission denied. Do not retry with the same credentials. Escalate to the user to provide alternative access."
	case "UPSTREAM_FAILURE":
		if serf.Retryable {
			advice = "Upstream service is temporarily unavailable. Retry with backoff."
		} else {
			advice = "Upstream service failure. Switch to an alternative resource or escalate."
		}
	case "INTERNAL_ERROR":
		advice = "Internal server error. Do not retry — escalate to the user."
	default:
		advice = fmt.Sprintf("Tool error: %s. Consider fixing arguments, switching tools, or answering directly.", serf.RawMessage)
	}

	// M-7 (2026-10-04): Use strings.Builder instead of repeated += allocation.
	var sb strings.Builder
	sb.WriteString(advice)
	for i, action := range serf.SuggestedActions {
		switch action.Type {
		case "SWITCH_RESOURCE":
			field, _ := action.Params["field"].(string)
			if field != "" {
				fmt.Fprintf(&sb, "\n[OPTION %d]: Try switching %s to a different value.", i+1, field)
			}
		case "ESCALATE_TO_USER":
			fmt.Fprintf(&sb, "\n[OPTION %d]: %s", i+1, action.Message)
		case "RETRY":
			fmt.Fprintf(&sb, "\n[OPTION %d]: Retry the call with adjusted parameters.", i+1)
		}
	}

	return fmt.Sprintf(ToolFailSERFFmt, toolName, serf.Category, sb.String())
}

// RepeatedToolFailure returns the tool with the highest task-level failure
// count for the task, so callers can decide whether a step failure is a
// deterministic/environmental tool refusal rather than generative uncertainty.
// Returns ("", 0) when the task has no recorded failures.
func (s *Spawner) RepeatedToolFailure(taskID string) (string, int) {
	s.taskFailMu.Lock()
	defer s.taskFailMu.Unlock()
	tool, max := "", 0
	for name, n := range s.taskToolFailCount[taskID] {
		if n > max {
			tool, max = name, n
		}
	}
	return tool, max
}

// incrTaskToolFail increments the task-level tool failure count and returns
// the effective count = max(stepCount, taskCount). The step-level count
// (toolFailCount local var in doSpawn) resets per step; this task-level
// counter persists across steps within the same task, so a tool failing
// in step 1, 2, and 3 accumulates to 3 and triggers the circuit-breaker.
// E1 fix (2026-10-02): two-layer failure count.
const maxTaskToolFailEntries = 1000 // cap; clearing is safe (loses counts for abandoned tasks)

func (s *Spawner) incrTaskToolFail(taskID, toolName string, stepCount int) int {
	s.taskFailMu.Lock()
	defer s.taskFailMu.Unlock()
	if s.taskToolFailCount == nil {
		s.taskToolFailCount = make(map[string]map[string]int)
	}
	// Cap to prevent unbounded growth from abandoned tasks.
	// audit L-3: previously cleared the ENTIRE map, losing circuit-breaker
	// state for all active tasks. Now evicts ~25% of entries, preserving
	// most active tasks' failure counts. Random map iteration ≈ random eviction.
	if len(s.taskToolFailCount) > maxTaskToolFailEntries {
		target := maxTaskToolFailEntries * 3 / 4
		for k := range s.taskToolFailCount {
			if len(s.taskToolFailCount) <= target {
				break
			}
			if k != taskID {
				delete(s.taskToolFailCount, k)
			}
		}
	}
	taskCounts := s.taskToolFailCount[taskID]
	if taskCounts == nil {
		taskCounts = make(map[string]int)
		s.taskToolFailCount[taskID] = taskCounts
	}
	taskCounts[toolName]++
	if taskCounts[toolName] > stepCount {
		return taskCounts[toolName]
	}
	return stepCount
}

// persistTraceOnError persists the accumulated trace to the task store when
// doSpawn returns an error. Without this, the trace (tool interactions from
// turns before the error) is lost, making the engine DB incomplete — eval
// §8.48.6 observed 28.3% of steps missing from the DB, almost all from error
// paths. Best-effort: taskStoreSet is nil-safe and ignores write errors
// (we're already on the error path; a store failure is not actionable here).
func (s *Spawner) persistTraceOnError(ctx context.Context, req *SpawnRequest, trace []store.ToolInteraction, providerID, modelID, capability string) {
	s.taskStoreSet(ctx, req.TaskID, req.StepID, &store.StepResult{
		Capability: capability,
		ProviderID: providerID,
		ModelID:    modelID,
		Trace:      trace,
		CreatedAt:  time.Now(),
	})
}

// recordCapabilityOutcome feeds execution telemetry to CapabilityProfileStore
// for Pareto-aware routing and IRT theta estimation. Best-effort: errors are
// logged but never propagate to the caller.
// Moved from spawner.go during god-class split.
func (s *Spawner) recordCapabilityOutcome(ctx context.Context, req *SpawnRequest, result *SpawnResult, latency time.Duration) {
	if s.capProfileStore == nil || result.ModelID == "" {
		return
	}
	capability := result.Output.Capability
	if capability == "" {
		return
	}
	success := result.Output.Status == schemas.StatusOK || result.Output.Status == schemas.StatusPartial
	tokenCost := float64(result.Output.TokenUsed)
	if err := s.capProfileStore.RecordOutcome(ctx, result.ModelID, capability, success, float64(result.TurnsUsed), float64(latency.Milliseconds()), tokenCost); err != nil {
		s.logger.Log("cap_profile_record_error", req.TaskID, req.StepID, map[string]any{"err": err.Error()})
	}
}
