package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/daybeam/vortex/schemas"
	"github.com/daybeam/vortex/store"
)

// TestAssembleWithManifestByteIdentical is the CCR safety contract (§2.1):
// the manifest must be a pure side-channel. Assemble's output is byte-for-byte
// the output of AssembleWithManifest, across all tiers (Hot, Warm with
// embedding, and no-store paths).
func TestAssembleWithManifestByteIdentical(t *testing.T) {
	mockStore := &mockExpStore{
		nodes: []*store.ExperienceNode{
			{NodeID: "node-1", Strategy: "Failed attempt", Outcome: "failure", ErrorSignal: "timeout"},
			{NodeID: "node-2", Strategy: "Success strategy", Outcome: "success", Confidence: 0.95},
		},
	}
	mockEmbed := &mockEmbedClient{}

	cases := []struct {
		name        string
		store       store.IExperienceStore
		embed       store.IEmbeddingClient
		taskSpec    string
		stepInput   string
		latestError string
	}{
		{name: "warm with embed", store: mockStore, embed: mockEmbed, taskSpec: "Main task spec", stepInput: "Step input", latestError: "err"},
		{name: "no store", store: nil, embed: nil, taskSpec: "spec", stepInput: "step", latestError: ""},
		{name: "long spec truncation", store: nil, embed: nil, taskSpec: longRunes(500), stepInput: "step", latestError: ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := NewActiveContextAssembler(tc.store, tc.embed, 4000)
			plain := a.Assemble(context.Background(), tc.taskSpec, tc.stepInput, tc.latestError, "cap", "role")
			withManifest, m := a.AssembleWithManifest(context.Background(), tc.taskSpec, tc.stepInput, tc.latestError, "cap", "role")
			if plain != withManifest {
				t.Fatalf("Assemble and AssembleWithManifest outputs differ (len %d vs %d)", len(plain), len(withManifest))
			}
			if tc.embed != nil && m.EmbedModel != "test-model" {
				t.Errorf("manifest EmbedModel = %q, want %q", m.EmbedModel, "test-model")
			}
		})
	}
}

// TestWarmManifestIdentity verifies the manifest names the injected experience
// nodes (CCR §2.1) — the identity previously lost inside Assemble.
func TestWarmManifestIdentity(t *testing.T) {
	mockStore := &mockExpStore{
		nodes: []*store.ExperienceNode{
			{NodeID: "node-1", Strategy: "Failed attempt", Outcome: "failure", ErrorSignal: "timeout"},
			{NodeID: "node-2", Strategy: "Success strategy", Outcome: "success", Confidence: 0.95},
		},
	}
	a := NewActiveContextAssembler(mockStore, &mockEmbedClient{}, 4000)

	_, m := a.AssembleWithManifest(context.Background(), "task", "step", "", "cap", "role")

	if len(m.ExperienceNodeIDs) != 2 || m.ExperienceNodeIDs[0] != "node-1" || m.ExperienceNodeIDs[1] != "node-2" {
		t.Errorf("manifest ExperienceNodeIDs = %v, want [node-1 node-2]", m.ExperienceNodeIDs)
	}
	if m.EmbedModel != "test-model" {
		t.Errorf("manifest EmbedModel = %q, want %q", m.EmbedModel, "test-model")
	}
}

// TestComputeCompositionReceipt verifies the receipt's core properties:
// correct digests (manual sha256 oracle), category/tier/source extraction,
// token accounting, and determinism.
func TestComputeCompositionReceipt(t *testing.T) {
	s := NewPromptAssembler(nil, nil, nil, nil)

	blk := TagBlockWithCategory(schemas.ContentBlock{Text: "hello world"}, GovTier1, CategoryRoleInstruction)
	blk.Metadata[MetadataSourceNodeIDs] = []string{"node-9"}
	blocks := []schemas.ContentBlock{
		blk,
		{Text: "uncategorized text"},
	}

	r := s.ComputeCompositionReceipt(blocks, "task-1", "step-2", "m", "p", 1000, []string{"skill-a"})

	if r.TaskID != "task-1" || r.StepID != "step-2" || r.Model != "m" || r.Provider != "p" {
		t.Errorf("receipt header fields wrong: %+v", r)
	}
	if r.BlockCount != 2 || len(r.Blocks) != 2 {
		t.Fatalf("BlockCount = %d, len(Blocks) = %d, want 2/2", r.BlockCount, len(r.Blocks))
	}
	// Digest oracle: manual sha256.
	want := sha256.Sum256([]byte("hello world"))
	if r.Blocks[0].SHA256 != hex.EncodeToString(want[:]) {
		t.Errorf("block 0 digest = %s, want %s", r.Blocks[0].SHA256, hex.EncodeToString(want[:]))
	}
	if r.Blocks[0].Category != CategoryRoleInstruction || r.Blocks[0].Tier != GovTier1 {
		t.Errorf("block 0 category/tier = %s/%s", r.Blocks[0].Category, r.Blocks[0].Tier)
	}
	if len(r.Blocks[0].SourceIDs) != 1 || r.Blocks[0].SourceIDs[0] != "node-9" {
		t.Errorf("block 0 SourceIDs = %v, want [node-9]", r.Blocks[0].SourceIDs)
	}
	if r.Blocks[1].Category != "uncategorized" {
		t.Errorf("block 1 category = %q, want uncategorized", r.Blocks[1].Category)
	}
	if len(r.SkillIDs) != 1 || r.SkillIDs[0] != "skill-a" {
		t.Errorf("SkillIDs = %v", r.SkillIDs)
	}
	if r.SystemTokens != r.Blocks[0].Tokens+r.Blocks[1].Tokens {
		t.Errorf("SystemTokens = %d, want sum of block tokens %d", r.SystemTokens, r.Blocks[0].Tokens+r.Blocks[1].Tokens)
	}
	// Determinism: same input, same receipt.
	r2 := s.ComputeCompositionReceipt(blocks, "task-1", "step-2", "m", "p", 1000, []string{"skill-a"})
	if r.Blocks[0].SHA256 != r2.Blocks[0].SHA256 || r.SystemTokens != r2.SystemTokens {
		t.Error("receipt is not deterministic across calls")
	}
}

// TestEmitCompositionReceiptNilLogger verifies the nil-safety contract
// (§2.3): a nil logger must never panic — the receipt is observability,
// not a gate.
func TestEmitCompositionReceiptNilLogger(t *testing.T) {
	s := &PromptAssembler{} // no logger, no budgetEnforcer
	s.emitCompositionReceipt([]schemas.ContentBlock{{Text: "x"}}, "m", "p", 10, "t", "s", nil)
}

// longRunes returns a spec of n runes (D-PROMPT-3 truncation path).
func longRunes(n int) string {
	b := make([]rune, n)
	for i := range b {
		b[i] = 'x'
	}
	return string(b)
}
