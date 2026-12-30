package core

import (
	"crypto/sha256"
	"encoding/hex"

	"github.com/daybeam/vortex/core/obs"
	"github.com/daybeam/vortex/schemas"
)

// Context Composition Receipt (CCR).
// See docs/completed/2026-12-20/CONTEXT_COMPOSITION_RECEIPT.md.
//
// Semantics (absorbed from Knolo): a receipt is an INTEGRITY check. It records
// which knowledge blocks entered a step's system prompt, at what content
// digest and token cost. It does NOT prove the model attended to any block,
// and it does NOT prove any answer derived from them is correct.
//
// Receipts carry digests, IDs and counts only — never block text — so the
// observability log does not leak injected memory content (same rationale as
// the confirmation gate's ArgsHash).

// Metadata keys used to carry source identity on assembled blocks.
const (
	// MetadataSourceNodeIDs holds the identity list (experience NodeIDs,
	// precedent IDs, …) of the sources whose text was folded into the block.
	MetadataSourceNodeIDs = "source_node_ids"
	// MetadataEmbedModel records the embedding model used for the Warm-tier
	// retrieval query that produced the block. Drift anchor only —
	// retrieval itself is not deterministic.
	MetadataEmbedModel = "embed_model"
)

// ReceiptBlock is the receipt entry for one final (post-fold, post-budget)
// system-prompt block.
type ReceiptBlock struct {
	Category  string   `json:"category"`
	Tier      string   `json:"tier,omitempty"`
	Tokens    int      `json:"tokens"`
	SHA256    string   `json:"sha256"`
	SourceIDs []string `json:"source_ids,omitempty"`
}

// CompositionReceipt records what knowledge entered a step's system prompt.
// Emitted once per PromptAssembler.Build as the context_composed obs event;
// queryable per task via orchestrator_get_logs.
type CompositionReceipt struct {
	TaskID       string         `json:"task_id"`
	StepID       string         `json:"step_id"`
	Model        string         `json:"model,omitempty"`
	Provider     string         `json:"provider,omitempty"`
	BlockCount   int            `json:"block_count"`
	SystemTokens int            `json:"system_tokens"`
	BudgetTokens int            `json:"budget_tokens"`
	SkillIDs     []string       `json:"skill_ids,omitempty"`
	Blocks       []ReceiptBlock `json:"blocks"`
}

// ComputeCompositionReceipt builds the receipt from the SAME final blocks
// ComputeContextProfile consumes (post-fold, post-budget — the form the model
// actually receives). Read-only with respect to the prompt: block text is
// hashed, never modified.
func (s *PromptAssembler) ComputeCompositionReceipt(
	blocks []schemas.ContentBlock,
	taskID, stepID, model, provider string,
	budgetTokens int,
	skillIDs []string,
) *CompositionReceipt {
	r := &CompositionReceipt{
		TaskID:       taskID,
		StepID:       stepID,
		Model:        model,
		Provider:     provider,
		BlockCount:   len(blocks),
		BudgetTokens: budgetTokens,
		SkillIDs:     skillIDs,
	}
	r.Blocks = make([]ReceiptBlock, 0, len(blocks))
	for i := range blocks {
		b := blocks[i]
		sum := sha256.Sum256([]byte(b.Text))
		rb := ReceiptBlock{
			Category: b.Category,
			SHA256:   hex.EncodeToString(sum[:]),
		}
		if rb.Category == "" {
			rb.Category = "uncategorized"
		}
		if tier, ok := b.Metadata[GovernanceMarker].(string); ok {
			rb.Tier = tier
		}
		if ids, ok := b.Metadata[MetadataSourceNodeIDs].([]string); ok && len(ids) > 0 {
			rb.SourceIDs = ids
		}
		if s.budgetEnforcer != nil {
			rb.Tokens = s.budgetEnforcer.EstimateTokens(b.Text)
			r.SystemTokens += rb.Tokens
		}
		r.Blocks = append(r.Blocks, rb)
	}
	return r
}

// emitCompositionReceipt logs the receipt for one Build as a best-effort obs
// event. Nil-safe on logger; a nil budgetEnforcer is tolerated by
// ComputeCompositionReceipt (token fields stay zero). Failure to emit must
// never fail the step: the receipt is observability, not a gate.
func (s *PromptAssembler) emitCompositionReceipt(
	finalBlocks []schemas.ContentBlock,
	model, provider string,
	budgetTokens int,
	taskID, stepID string,
	skillIDs []string,
) {
	if s.logger == nil {
		return
	}
	rcpt := s.ComputeCompositionReceipt(finalBlocks, taskID, stepID, model, provider, budgetTokens, skillIDs)
	s.logger.Log(obs.EventContextComposed, taskID, stepID, map[string]any{
		"receipt": rcpt,
	})
}
