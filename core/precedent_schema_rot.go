package core

import (
	"github.com/daybeam/vortex/core/obs"
	"github.com/daybeam/vortex/schemas"
)

// Belief receipts (MEMORY_BELIEF_RECEIPTS P-A, 2026-12-26) — the two write-backs
// the precedent prompt path used to throw away.
//
// The schema gate's refusal is free evidence that a precedent's recorded tool
// schema is stale; these helpers turn it into state on the precedent (through the
// store, which serialises with PersistAll), and handle the revival half: when
// the recorded hashes match again the counter is cleared (suspend, never delete).

// reviveSuspendedPrecedents clears the rot counter of a suspended precedent whose
// recorded schema hashes match the registry again. In production the pointer
// passed in aliases the store's map value, so a successful clear makes the
// candidate eligible again for TopNPrecedents in the same build.
func (s *PromptAssembler) reviveSuspendedPrecedents(precedents []*schemas.DecisionNode, current map[string]string) {
	if s.expStore == nil {
		return
	}
	for _, p := range precedents {
		if p == nil || p.SchemaRotCount < schemaRotSuspendThreshold {
			continue
		}
		if !schemas.PrecedentPassesSchemaGate(p.SchemaHashes, current) {
			continue // still stale — TopNPrecedents skips it
		}
		n := s.expStore.ClearSchemaRotQuarantine(p.ID)
		if n == 0 {
			continue
		}
		if p.SchemaRotCount >= schemaRotSuspendThreshold {
			// p was a copy, not the store's node (hand-built callers): clear the
			// local copy too, or TopNPrecedents would skip a revived candidate.
			p.SchemaRotCount = 0
		}
		if s.logger != nil {
			s.logger.Log(obs.EventSchemaRotQuarantine, "", "", map[string]any{
				"source":            "precedent_revival",
				"precedent_id":      p.ID,
				"cleared_rot_count": n,
			})
		}
	}
}

// recordSchemaRot writes one free disconfirmation back to the precedent that the
// schema gate just refused. Returns the accumulated SchemaRotCount after this
// refusal (0 when there is no store or the id is unknown).
func (s *PromptAssembler) recordSchemaRot(id string) int {
	if s.expStore == nil || id == "" {
		return 0
	}
	return s.expStore.RecordSchemaRotQuarantine(id)
}
