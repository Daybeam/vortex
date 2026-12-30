package core

import (
	"github.com/daybeam/vortex/core/obs"
	"github.com/daybeam/vortex/schemas"
	"github.com/daybeam/vortex/store"
)

// Belief receipts (MEMORY_BELIEF_RECEIPTS P-C, 2026-12-27): CCR injection attribution.
//
// The Context Composition Receipt (core/context_composition_receipt.go) already logs,
// once per prompt build, which experience nodes were folded into the step's system
// prompt (source_node_ids on the blocks). That event had zero consumers — the raw
// material for "did the beliefs we injected help this step?" was being written and
// never read. This reads it back at task completion and writes a belief update:
//
//   - injected + step ended ok       → corroboration (store.RecordInjectionOutcome
//     slides Confidence and moves LastSeen);
//   - injected + step failed/blocked → soft counter only (never a confidence cut:
//     a failed step has many causes and an injected belief is not necessarily one).
//
// Fail-soft by design: no logger, no log file (old tasks), a decode miss or a node
// pruned since injection all leave reflection exactly as it was.

// applyInjectionAttribution reads the task's context_composed events and applies
// one outcome per (step, injected node) pair. Returns how many writes the store
// accepted (0 when there was nothing to attribute, which is the common case for
// tasks that injected no experience nodes).
func (re *ReflectionEngine) applyInjectionAttribution(taskID string, graph *schemas.TaskGraph, records []store.StepRecord) int {
	if re == nil || re.expStore == nil || re.logger == nil || graph == nil || taskID == "" {
		return 0
	}
	// Log() enqueues to the writer goroutine; without this barrier the events of
	// this very task may still be in the channel and the receipt would be missed
	// (the visibility assumption MEMORY_BELIEF_RECEIPTS §3 asked to verify).
	re.logger.Flush()
	events, err := re.logger.ReadTaskLogs(taskID)
	if err != nil || len(events) == 0 {
		return 0
	}
	perStep := contextComposedSourceIDs(events)
	if len(perStep) == 0 {
		return 0
	}
	confByStep := make(map[string]float64, len(records))
	for _, r := range records {
		confByStep[r.StepID] = r.Confidence
	}
	applied := 0
	for stepID, ids := range perStep {
		step := graph.Steps[stepID]
		if step == nil {
			continue
		}
		switch step.Status {
		case schemas.StepOK:
			evidence := confByStep[stepID]
			for _, id := range ids {
				if re.expStore.RecordInjectionOutcome(id, true, evidence) {
					applied++
				}
			}
		case schemas.StepFailed, schemas.StepBlocked:
			for _, id := range ids {
				if re.expStore.RecordInjectionOutcome(id, false, 0) {
					applied++
				}
			}
		}
	}
	return applied
}

// contextComposedSourceIDs maps each step to the node ids its LAST context_composed
// receipt names. A step can build its prompt more than once (retry, refine); only the
// prompt that was actually answered should be attributed, so the last receipt wins —
// including an empty one (a retried prompt with no injection drops the earlier ids).
//
// Events arrive as the JSON-decoded log lines (ReadTaskLogs returns []map[string]any),
// so everything is navigated defensively: a malformed line is skipped, never fatal.
func contextComposedSourceIDs(events []map[string]any) map[string][]string {
	out := make(map[string][]string)
	want := string(obs.EventContextComposed)
	for _, ev := range events {
		if ev == nil {
			continue
		}
		if s, _ := ev["event"].(string); s != want {
			continue
		}
		stepID, _ := ev["step_id"].(string)
		if stepID == "" {
			continue
		}
		detail, _ := ev["detail"].(map[string]any)
		receipt, _ := detail["receipt"].(map[string]any)
		blocks, _ := receipt["blocks"].([]any)
		ids := make([]string, 0)
		for _, b := range blocks {
			bm, _ := b.(map[string]any)
			if bm == nil {
				continue
			}
			raw, _ := bm["source_ids"].([]any)
			for _, v := range raw {
				if s, ok := v.(string); ok && s != "" {
					ids = append(ids, s)
				}
			}
		}
		if len(ids) == 0 {
			delete(out, stepID)
			continue
		}
		out[stepID] = ids
	}
	return out
}
