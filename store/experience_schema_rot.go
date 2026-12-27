package store

import "time"

// Belief receipts (MEMORY_BELIEF_RECEIPTS P-A, 2026-12-26).
//
// The schema gate in core/prompt_assembler_context.go already knows, for free,
// that a decision precedent's recorded tool schema no longer matches — and used
// to discard that knowledge after logging a count. These two methods turn it
// into state on the precedent itself (in-memory map, persisted by the next
// PersistAll): a precedent refused three times in a row is suspended from
// candidate selection (not deleted), and a schema that matches again revives it.
//
// Writes go through the store's lock because the pointers handed out by
// QueryDecisionPrecedents alias the map values that PersistAll snapshots.

// RecordSchemaRotQuarantine adds one quarantine to the precedent's counter and
// stamps LastQuarantined. Returns the new total (0 when the id is unknown — a
// stale id must not fail a prompt build).
func (es *ExperienceStore) RecordSchemaRotQuarantine(id string) int {
	if es == nil || id == "" {
		return 0
	}
	es.Mu.Lock()
	defer es.Mu.Unlock()
	p, ok := es.DecisionPrecedents[id]
	if !ok || p == nil {
		return 0
	}
	p.SchemaRotCount++
	p.LastQuarantined = time.Now()
	return p.SchemaRotCount
}

// ClearSchemaRotQuarantine resets the counter after the precedent's recorded
// schema hashes match the registry again (suspend, never delete). LastQuarantined
// stays as the historical stamp of the last refusal. Returns the count that was
// cleared (0 when there was nothing to clear).
func (es *ExperienceStore) ClearSchemaRotQuarantine(id string) int {
	if es == nil || id == "" {
		return 0
	}
	es.Mu.Lock()
	defer es.Mu.Unlock()
	p, ok := es.DecisionPrecedents[id]
	if !ok || p == nil || p.SchemaRotCount == 0 {
		return 0
	}
	prev := p.SchemaRotCount
	p.SchemaRotCount = 0
	return prev
}
