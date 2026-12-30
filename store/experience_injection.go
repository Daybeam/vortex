package store

import "time"

// Belief receipts (MEMORY_BELIEF_RECEIPTS P-C, 2026-12-27).
//
// The context composition receipt already records which experience nodes were
// injected into each step's prompt (source_node_ids), and reflection reads it
// back at task completion. What was missing is this write: without it the
// receipt had zero consumers and a belief that kept succeeding never moved.
//
// Attribution is deliberately asymmetric:
//   - injected + step succeeded → corroboration: Confidence slides via the same
//     (n-1)·old + x)/n formula familyKeyStats uses, and LastSeen moves forward;
//   - injected + step failed → only the soft InjectedFailureCount is bumped.
//     A failed step has many causes and an injected belief is not necessarily one
//     of them (over-attribution is as dangerous as over-generalisation), so the
//     soft counter is observation for now — no confidence change, no eviction.

// RecordInjectionOutcome applies one CCR-attributed outcome to an experience node.
// Returns false when the node is unknown (an id from another store, e.g. a
// decision precedent, or a node pruned since injection).
func (es *ExperienceStore) RecordInjectionOutcome(nodeID string, success bool, evidence float64) bool {
	if es == nil || nodeID == "" {
		return false
	}
	es.Mu.Lock()
	defer es.Mu.Unlock()
	n, ok := es.Nodes[nodeID]
	if !ok || n == nil {
		return false
	}
	if !success {
		n.InjectedFailureCount++
		return true
	}
	n.InjectedCount++
	x := evidence
	if x < 0 {
		x = 0
	}
	if x > 1 {
		x = 1
	}
	sample := float64(n.InjectedCount)
	n.Confidence = ((sample-1)*n.Confidence + x) / sample
	n.LastSeen = time.Now()
	return true
}
