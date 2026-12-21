package core

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/daybeam/vortex/config"
	"github.com/daybeam/vortex/schemas"
)

// MockProvider implements providers.Provider for testing
type MockProvider struct {
	name string
}

func (m *MockProvider) Name() string { return m.name }
func (m *MockProvider) CountTokens(ctx context.Context, text string) (int, error) {
	// Simple heuristic for testing: 1 token per 4 chars
	return len(text) / 4, nil
}
func (m *MockProvider) Complete(ctx context.Context, req schemas.CompleteRequest) (*schemas.ProviderResponse, error) {
	return &schemas.ProviderResponse{Text: "test"}, nil
}
func (m *MockProvider) StreamComplete(ctx context.Context, req schemas.CompleteRequest, onChunk func(string) error) (*schemas.ProviderResponse, error) {
	if onChunk != nil {
		_ = onChunk("test")
	}
	return &schemas.ProviderResponse{Text: "test"}, nil
}
func (m *MockProvider) Embed(ctx context.Context, text string) ([]float32, error) {
	return nil, nil
}

func TestSievePipeline(t *testing.T) {
	reg := &config.Registry{
		Providers: make(map[string]*config.ProviderConfig),
	}
	reg.Providers["gemini"] = &config.ProviderConfig{
		Provider:               "gemini",
		MaxContextWindow:       1000, // Low limit for testing
		EffectiveContextWindow: 500,
		TokenLimit:             1200,
	}

	cm := NewContextManager(reg)
	provider := &MockProvider{name: "gemini"}

	// 1. Construct a "Dirty" and "Overloaded" context
	systemPrompt := "You are an S2T Agent. Goal: Analyze NVDA. " + strings.Repeat("System State Snapshot: OK\n", 20)
	userPrompt := "User: Start analysis\n" +
		strings.Repeat("[2026-07-08 12:00:00] Processing data... Progress: 10%\n", 50) +
		"Assistant: I found some data.\n" +
		strings.Repeat("[2026-07-08 12:00:01] Fetching from API... Progress: 20%\n", 50) +
		"User: Continue\n" +
		"Assistant: Final Result: NVDA is Bullish."

	req := &schemas.CompleteRequest{
		System: systemPrompt,
		User:   userPrompt,
	}

	// 2. Audit
	res, err := cm.Audit(context.Background(), provider, req)
	if err != nil {
		t.Fatalf("Audit failed: %v", err)
	}
	fmt.Printf("Audit Decision: %v, Original Tokens: %d, Action: %s\n", res.Decision, res.OriginalTokens, res.ActionTaken)

	// 3. Squeeze
	squeezedReq, squeezeRes, err := cm.Squeeze(context.Background(), provider, req, res.Decision)
	if err != nil {
		t.Fatalf("Squeeze failed: %v", err)
	}
	fmt.Printf("Squeeze Result: Compressed Tokens: %d, Ratio: %.2f\n", squeezeRes.CompressedTokens, squeezeRes.CompressionRatio)

	// 4. Semantic Verification
	if !strings.Contains(squeezedReq.System, "Goal: Analyze NVDA") {
		t.Errorf("Critical goal lost in system prompt")
	}
	if !strings.Contains(squeezedReq.User, "Final Result: NVDA is Bullish") {
		t.Errorf("Critical result lost in user prompt")
	}
	if strings.Contains(squeezedReq.User, "Progress: 10%") {
		t.Errorf("Noise not removed by RTK-Filter")
	}
}

func TestAudit_UnconfiguredContextWindow_DoesNotFalsePositiveCritical(t *testing.T) {
	// Regression test for the 2026-07-12 fix: a provider with no
	// max_context_window/effective_context_window/token_limit configured
	// (the common case for most providers in config_windows.json -- gemini,
	// gemma, openai, deepseek-v4-flash, sensenova-*, local/ollama) must not
	// be treated as having a hard limit of 0 tokens. Before the fix, this
	// exact setup made Audit() classify every non-empty prompt as
	// LevelCritical/HARD_LIMIT_BREACH_FORK on turn 0, which cascaded into an
	// unconditional DYNAMIC_ESCALATION_REQUIRED failure for every task using
	// an unconfigured provider.
	reg := &config.Registry{
		Providers: make(map[string]*config.ProviderConfig),
	}
	reg.Providers["gemini"] = &config.ProviderConfig{
		Provider: "gemini",
		// Deliberately NOT setting MaxContextWindow/EffectiveContextWindow/
		// TokenLimit, matching config_windows.json's actual "gemini" entry.
	}

	cm := NewContextManager(reg)
	provider := &MockProvider{name: "gemini"}

	req := &schemas.CompleteRequest{
		System: "You are a helpful assistant.",
		User:   "Please do a short, ordinary task.",
	}

	res, err := cm.Audit(context.Background(), provider, req)
	if err != nil {
		t.Fatalf("Audit failed: %v", err)
	}
	if res.Decision != LevelNone {
		t.Fatalf("expected LevelNone for an unconfigured context window, got %v (action: %s)", res.Decision, res.ActionTaken)
	}
}

func TestAudit_BrandingMatch(t *testing.T) {
	// Verify that Audit correctly matches the provider by its brand name
	// (e.g. "sensenova") rather than the technical implementation name ("openai").
	reg := &config.Registry{
		Providers: make(map[string]*config.ProviderConfig),
	}
	reg.Providers["sensenova-6.7-flash"] = &config.ProviderConfig{
		Provider:               "sensenova",
		MaxContextWindow:       1000,
		EffectiveContextWindow: 500,
		TokenLimit:             1200,
	}

	cm := NewContextManager(reg)
	provider := &MockProvider{name: "sensenova"}

	req := &schemas.CompleteRequest{
		System: "You are a helpful assistant.",
		User:   "Short task.",
	}

	res, err := cm.Audit(context.Background(), provider, req)
	if err != nil {
		t.Fatalf("Audit failed: %v", err)
	}
	if res.ActionTaken == "NO_LIMIT_CONFIGURED" {
		t.Errorf("Audit failed to match provider branding; got NO_LIMIT_CONFIGURED")
	}
}

func TestApplyRTK(t *testing.T) {
	input := "[2026-07-08 12:00:00] Start\nProgress: 50%\nProcessing something... 100%\nUpdating database...\nKeep this line."
	got := applyRTK(input)
	if strings.Contains(got, "[2026-07-08") {
		t.Error("Timestamp not removed")
	}
	if strings.Contains(got, "Progress:") {
		t.Error("Progress log not removed")
	}
	if strings.Contains(got, "Processing") {
		t.Error("Processing log not removed")
	}
	if !strings.Contains(got, "Keep this line.") {
		t.Error("Valid content lost")
	}
}

func TestApplyLogCompress_PreservesErrorsAndStackTraces(t *testing.T) {
	input := `[2026-07-08 12:00:00] Start task
[2026-07-08 12:00:01] INFO: Step 1
[2026-07-08 12:00:02] INFO: Step 2
[2026-07-08 12:00:03] INFO: Step 3
[2026-07-08 12:00:04] INFO: Step 4
[2026-07-08 12:00:05] INFO: Step 5
[2026-07-08 12:00:06] FATAL: Connection reset by peer
	at main.connectDB(db.go:42)
[2026-07-08 12:00:07] Progress: 99%`

	got := applyLogCompress(input)

	// FATAL and stack trace line must be preserved
	if !strings.Contains(got, "FATAL: Connection reset by peer") {
		t.Error("FATAL error line was lost")
	}
	if !strings.Contains(got, "at main.connectDB(db.go:42)") {
		t.Error("Stack trace line was lost")
	}
	// Timestamps on error line should be preserved
	if !strings.Contains(got, "[2026-07-08 12:00:06] FATAL") {
		t.Error("Timestamp on FATAL error line should be preserved")
	}
	// Progress line should be removed
	if strings.Contains(got, "Progress: 99%") {
		t.Error("Progress line should be removed")
	}
	// Repetitive INFO lines (>3) should be capped
	lines := strings.Split(got, "\n")
	infoCount := 0
	for _, l := range lines {
		if strings.Contains(l, "INFO: Step") {
			infoCount++
		}
	}
	if infoCount > 3 {
		t.Errorf("Expected at most 3 INFO lines, got %d", infoCount)
	}
}

func TestApplyJSONCompress_FoldsLargeArraysAndPreservesErrors(t *testing.T) {
	// Construct a JSON array of 10 items with 1 error item at index 5
	items := make([]string, 10)
	for i := 0; i < 10; i++ {
		if i == 5 {
			items[i] = `{"id": 5, "status": "failed", "error": "timeout"}`
		} else {
			items[i] = fmt.Sprintf(`{"id": %d, "status": "ok"}`, i)
		}
	}
	jsonInput := "[" + strings.Join(items, ",") + "]"

	got := applyJSONCompress(jsonInput)

	// Must contain boundary items (id 0, 1, 8, 9) and error item (id 5)
	if !strings.Contains(got, `"id":0`) && !strings.Contains(got, `"id": 0`) {
		t.Error("Head boundary item 0 lost")
	}
	if !strings.Contains(got, `"id":5`) && !strings.Contains(got, `"id": 5`) {
		t.Error("Error item 5 lost")
	}
	if !strings.Contains(got, `"_compressed_count":3`) && !strings.Contains(got, `"_compressed_count": 3`) {
		t.Errorf("Expected _compressed_count fold marker, got: %s", got)
	}
}

func TestApplyCodeCompress_FoldsLargeFunctionBodies(t *testing.T) {
	codeLines := []string{
		"package main",
		"import \"fmt\"",
		"func heavyCalculation() int {",
	}
	for i := 0; i < 20; i++ {
		codeLines = append(codeLines, fmt.Sprintf("\tval%d := %d * 2", i, i))
	}
	codeLines = append(codeLines, "\treturn 42", "}")

	input := strings.Join(codeLines, "\n")
	got := applyCodeCompress(input)

	if !strings.Contains(got, "func heavyCalculation() int {") {
		t.Error("Function signature lost")
	}
	if !strings.Contains(got, "/* ... 21 lines compressed ... */") {
		t.Errorf("Expected body compression marker, got: %s", got)
	}
}

func TestApplySessionDedup(t *testing.T) {
	longLine := strings.Repeat("A", 150)
	input := longLine + "\n" + longLine + "\nShort line.\n" + longLine
	got := applySessionDedup(input)
	count := strings.Count(got, "AAAA")
	if count > 150 { // Should only have one occurrence of longLine
		t.Errorf("Deduplication failed, found %d occurrences of long block", count/150)
	}
	if !strings.Contains(got, "Short line.") {
		t.Error("Short line lost")
	}
}

func TestApplySemanticPruning(t *testing.T) {
	// Phase 4: marker-agnostic paragraph dedup + head/tail preservation.
	// Input has no blank lines → line-level fallback. Duplicate lines ("Line 2",
	// "Line 3") should be deduped by sha256 hash.
	input := "User: Task 1\nLine 2\nLine 3\nAssistant: OK\nUser: Task 2\nLine 2\nLine 3\nUser: Task 3\nAssistant: OK 3\nUser: Task 4\nAssistant: OK 4\nUser: Task 5\nAssistant: Final result."
	got := ApplySemanticPruning(input)
	if !strings.Contains(got, "Task 1") {
		t.Error("Head (Task 1) lost")
	}
	if !strings.Contains(got, "Final result.") {
		t.Error("Tail lost")
	}
	// Dedup: "Line 2" should appear only once.
	if c := strings.Count(got, "Line 2"); c != 1 {
		t.Errorf("dedup failed: 'Line 2' appears %d times, want 1", c)
	}
	// Dedup: "Line 3" should appear only once.
	if c := strings.Count(got, "Line 3"); c != 1 {
		t.Errorf("dedup failed: 'Line 3' appears %d times, want 1", c)
	}
}

func TestApplySemanticPruning_ParagraphLevel(t *testing.T) {
	// Text with blank-line-separated paragraphs → paragraph-level path.
	// Middle paragraphs with > 3 lines should get "[compressed]" marker.
	paragraphs := []string{
		"Goal: analyze the dataset",
		"Context: the dataset has 1000 rows",
		"Step 1: load data\nline 2\nline 3\nline 4\nline 5",
		"Step 2: clean data\nline 2\nline 3\nline 4\nline 5",
		"Step 3: transform\nline 2\nline 3\nline 4\nline 5",
		"Step 4: analyze\nline 2\nline 3\nline 4\nline 5",
		"Step 5: visualize\nline 2\nline 3\nline 4\nline 5",
		"Result: analysis complete",
		"Conclusion: ready for review",
	}
	input := strings.Join(paragraphs, "\n\n")
	got := ApplySemanticPruning(input)

	// Head preserved.
	if !strings.Contains(got, "Goal: analyze") {
		t.Error("head paragraph lost")
	}
	// Tail preserved.
	if !strings.Contains(got, "Conclusion: ready for review") {
		t.Error("tail paragraph lost")
	}
	// Middle paragraphs with > 3 lines should be compressed.
	if !strings.Contains(got, "... [compressed]") {
		t.Error("middle paragraphs not compressed")
	}
	// Compressed paragraphs should not contain their 5th line.
	if strings.Contains(got, "line 5") {
		t.Error("compressed paragraph should not contain line 5")
	}
}

func TestApplySemanticPruning_DedupByHash(t *testing.T) {
	// Identical paragraphs should be deduped even if they appear far apart.
	paragraphs := []string{
		"Head paragraph",
		"Unique content A",
		"Repeated block\nline 2\nline 3",
		"Unique content B",
		"Repeated block\nline 2\nline 3", // duplicate
		"Unique content C",
		"Unique content D",
		"Tail paragraph",
	}
	input := strings.Join(paragraphs, "\n\n")
	got := ApplySemanticPruning(input)

	count := strings.Count(got, "Repeated block")
	if count != 1 {
		t.Errorf("dedup by hash failed: 'Repeated block' appears %d times, want 1", count)
	}
}

func TestApplySemanticPruning_TooShortToPrune(t *testing.T) {
	// <= 5 paragraphs → return unchanged.
	input := "Line 1\nLine 2\nLine 3\nLine 4\nLine 5"
	got := ApplySemanticPruning(input)
	if got != input {
		t.Errorf("expected unchanged for short input; got %q", got)
	}
}

func TestApplySemanticPruning_LowDensityDropped(t *testing.T) {
	// Middle paragraphs with low density (mostly whitespace) should be dropped.
	paragraphs := []string{
		"Head paragraph with content",
		"Unique content A",
		"   \n   \n   \n   ", // low density (mostly spaces)
		"Unique content B",
		"Unique content C",
		"Unique content D",
		"Unique content E",
		"Tail paragraph with content",
	}
	input := strings.Join(paragraphs, "\n\n")
	got := ApplySemanticPruning(input)

	// The low-density paragraph should be dropped.
	if strings.Contains(got, "   \n   \n") {
		t.Error("low-density paragraph should have been dropped")
	}
	// Head and tail should still be present.
	if !strings.Contains(got, "Head paragraph") {
		t.Error("head lost")
	}
	if !strings.Contains(got, "Tail paragraph") {
		t.Error("tail lost")
	}
}

// --- Integration / Boundary tests (audit M5) ---

func TestSqueeze_LevelNone_ReturnsOriginal(t *testing.T) {
	reg := &config.Registry{Providers: make(map[string]*config.ProviderConfig)}
	cm := NewContextManager(reg)
	provider := &MockProvider{name: "test"}

	req := &schemas.CompleteRequest{
		System: "System prompt",
		User:   "User prompt",
	}
	squeezedReq, result, err := cm.Squeeze(context.Background(), provider, req, LevelNone)
	if err != nil {
		t.Fatalf("Squeeze failed: %v", err)
	}
	if squeezedReq != req {
		t.Error("expected original request returned for LevelNone")
	}
	if result.Decision != LevelNone {
		t.Errorf("expected LevelNone, got %v", result.Decision)
	}
	if result.CompressionRatio != 1.0 {
		t.Errorf("expected ratio 1.0, got %f", result.CompressionRatio)
	}
}

func TestAudit_HardLimitBreachFork(t *testing.T) {
	reg := &config.Registry{
		Providers: map[string]*config.ProviderConfig{
			"p1": {Provider: "test", MaxContextWindow: 100, EffectiveContextWindow: 80, TokenLimit: 50},
		},
	}
	cm := NewContextManager(reg)
	provider := &MockProvider{name: "test"}

	req := &schemas.CompleteRequest{
		System: strings.Repeat("x", 400), // 100 tokens by MockProvider heuristic
		User:   strings.Repeat("y", 400), // 100 tokens
	}
	res, err := cm.Audit(context.Background(), provider, req)
	if err != nil {
		t.Fatalf("Audit failed: %v", err)
	}
	if res.Decision != LevelCritical {
		t.Errorf("expected LevelCritical, got %v (action: %s)", res.Decision, res.ActionTaken)
	}
	if res.ActionTaken != "HARD_LIMIT_BREACH_FORK" {
		t.Errorf("expected HARD_LIMIT_BREACH_FORK, got %s", res.ActionTaken)
	}
}

func TestAudit_ForceFork(t *testing.T) {
	reg := &config.Registry{
		Providers: map[string]*config.ProviderConfig{
			"p1": {Provider: "test", MaxContextWindow: 100, EffectiveContextWindow: 80, TokenLimit: 0},
		},
	}
	cm := NewContextManager(reg)
	provider := &MockProvider{name: "test"}

	// totalTokens > effectiveMaxCtx but < tokenLimit (which defaults to effectiveMaxCtx)
	// With MaxContextWindow=100, ReserveTokens defaults to 4096 which exceeds maxCtx,
	// so reserve is skipped and effectiveMaxCtx = 100.
	// Need totalTokens > 100 but tokenLimit defaults to effectiveMaxCtx=100 too,
	// so this will be HARD_LIMIT_BREACH_FORK. To get FORCE_FORK we need
	// totalTokens > effectiveMaxCtx but <= tokenLimit. Set TokenLimit high.
	reg.Providers["p1"].TokenLimit = 500

	req := &schemas.CompleteRequest{
		System: strings.Repeat("x", 400), // 100 tokens
		User:   strings.Repeat("y", 400), // 100 tokens
	}
	res, err := cm.Audit(context.Background(), provider, req)
	if err != nil {
		t.Fatalf("Audit failed: %v", err)
	}
	if res.Decision != LevelCritical {
		t.Errorf("expected LevelCritical, got %v (action: %s)", res.Decision, res.ActionTaken)
	}
	if res.ActionTaken != "FORCE_FORK" {
		t.Errorf("expected FORCE_FORK, got %s", res.ActionTaken)
	}
}

func TestAudit_ProtectedZoneOverrunFork(t *testing.T) {
	reg := &config.Registry{
		Providers: map[string]*config.ProviderConfig{
			"p1": {Provider: "test", MaxContextWindow: 100, EffectiveContextWindow: 80, TokenLimit: 500},
		},
	}
	cm := NewContextManager(reg)
	provider := &MockProvider{name: "test"}

	// Protected zone > 75% of maxCtx (100) → need > 75 tokens in protected
	// 76 tokens = 304 chars
	protectedText := strings.Repeat("p", 304) // 76 tokens

	req := &schemas.CompleteRequest{
		ProtectedSystemBlocks: []schemas.ContentBlock{{Type: "text", Text: protectedText}},
		User:                   "short",
	}
	res, err := cm.Audit(context.Background(), provider, req)
	if err != nil {
		t.Fatalf("Audit failed: %v", err)
	}
	if res.Decision != LevelCritical {
		t.Errorf("expected LevelCritical, got %v (action: %s)", res.Decision, res.ActionTaken)
	}
	if res.ActionTaken != "PROTECTED_ZONE_OVERRUN_FORK" {
		t.Errorf("expected PROTECTED_ZONE_OVERRUN_FORK, got %s", res.ActionTaken)
	}
}

func TestAudit_LevelAggressive_SemanticPruning(t *testing.T) {
	reg := &config.Registry{
		Providers: map[string]*config.ProviderConfig{
			"p1": {Provider: "test", MaxContextWindow: 1000, EffectiveContextWindow: 200, TokenLimit: 1500},
		},
	}
	cm := NewContextManager(reg)
	provider := &MockProvider{name: "test"}

	// Volatile tokens > compressibleBudget (effCtx - uncompressible - reserve)
	// effCtx=200, uncompressible=0 (no protected), reserve skipped (4096 > 1000)
	// compressibleBudget = 200 - 0 - 0 = 200
	// Need volatile > 200 tokens = 800 chars
	req := &schemas.CompleteRequest{
		System: "short",
		User:   strings.Repeat("u", 1000), // 250 tokens
	}
	res, err := cm.Audit(context.Background(), provider, req)
	if err != nil {
		t.Fatalf("Audit failed: %v", err)
	}
	if res.Decision != LevelAggressive {
		t.Errorf("expected LevelAggressive, got %v (action: %s)", res.Decision, res.ActionTaken)
	}
	if res.ActionTaken != "SEMANTIC_PRUNING" {
		t.Errorf("expected SEMANTIC_PRUNING, got %s", res.ActionTaken)
	}
}

func TestAudit_LevelLight_StructuralDedup(t *testing.T) {
	reg := &config.Registry{
		Providers: map[string]*config.ProviderConfig{
			"p1": {Provider: "test", MaxContextWindow: 1000, EffectiveContextWindow: 400, TokenLimit: 1500},
		},
	}
	cm := NewContextManager(reg)
	provider := &MockProvider{name: "test"}

	// compressibleBudget = 400 - 0 - 0 = 400
	// Need volatile > 200 (budget/2) but <= 400
	// 300 tokens = 1200 chars
	req := &schemas.CompleteRequest{
		System: "short",
		User:   strings.Repeat("u", 1200), // 300 tokens
	}
	res, err := cm.Audit(context.Background(), provider, req)
	if err != nil {
		t.Fatalf("Audit failed: %v", err)
	}
	if res.Decision != LevelLight {
		t.Errorf("expected LevelLight, got %v (action: %s)", res.Decision, res.ActionTaken)
	}
	if res.ActionTaken != "STRUCTURAL_DEDUP" {
		t.Errorf("expected STRUCTURAL_DEDUP, got %s", res.ActionTaken)
	}
}

func TestAudit_ProviderNotInRegistry(t *testing.T) {
	reg := &config.Registry{Providers: make(map[string]*config.ProviderConfig)}
	cm := NewContextManager(reg)
	provider := &MockProvider{name: "nonexistent"}

	req := &schemas.CompleteRequest{
		System: "test",
		User:   "test",
	}
	res, err := cm.Audit(context.Background(), provider, req)
	if err != nil {
		t.Fatalf("Audit failed: %v", err)
	}
	if res.Decision != LevelNone {
		t.Errorf("expected LevelNone when provider not in registry, got %v", res.Decision)
	}
}

func TestSqueeze_ProtectedBlocksPreserved(t *testing.T) {
	reg := &config.Registry{Providers: make(map[string]*config.ProviderConfig)}
	cm := NewContextManager(reg)
	provider := &MockProvider{name: "test"}

	protectedText := "PROTECTED: Critical SOP rules that must survive."
	req := &schemas.CompleteRequest{
		ProtectedSystemBlocks: []schemas.ContentBlock{{Type: "text", Text: protectedText}},
		System:                 "Volatile system content",
		User:                   "Volatile user content with some noise Progress: 50%",
	}
	squeezedReq, _, err := cm.Squeeze(context.Background(), provider, req, LevelLight)
	if err != nil {
		t.Fatalf("Squeeze failed: %v", err)
	}
	// Protected blocks should be carried through unchanged
	if len(squeezedReq.ProtectedSystemBlocks) != 1 {
		t.Fatalf("expected 1 protected system block, got %d", len(squeezedReq.ProtectedSystemBlocks))
	}
	if squeezedReq.ProtectedSystemBlocks[0].Text != protectedText {
		t.Error("protected system block text was modified")
	}
	// Protected content should appear in the flat System string
	if !strings.Contains(squeezedReq.System, protectedText) {
		t.Error("protected text not found in flat System string")
	}
}

func TestSqueeze_LevelAggressive_AnchorVerification(t *testing.T) {
	reg := &config.Registry{Providers: make(map[string]*config.ProviderConfig)}
	cm := NewContextManager(reg)
	provider := &MockProvider{name: "test"}

	// Include an anchor ("Goal:") in the original text
	req := &schemas.CompleteRequest{
		System: "Goal: Analyze NVDA",
		User:   "Processing data... Progress: 10%\nFinal Result: NVDA is Bullish",
	}
	squeezedReq, result, err := cm.Squeeze(context.Background(), provider, req, LevelAggressive)
	if err != nil {
		t.Fatalf("Squeeze failed: %v", err)
	}
	// Should not trigger ANCHOR_LOSS_FORCE_FORK since "Goal:" is preserved
	if result.ActionTaken != "" && strings.HasPrefix(result.ActionTaken, "ANCHOR_LOSS") {
		t.Errorf("unexpected anchor loss: %s", result.ActionTaken)
	}
	// Goal anchor should survive
	if !strings.Contains(squeezedReq.System, "Goal:") {
		t.Error("anchor 'Goal:' lost during aggressive compression")
	}
}

func TestVerifyAnchors_DetectsLoss(t *testing.T) {
	reg := &config.Registry{Providers: make(map[string]*config.ProviderConfig)}
	cm := NewContextManager(reg)

	original := "Goal: Analyze NVDA\nDecisionID: abc-123\nSome other content"
	compressed := "Some other content" // Both anchors removed

	faithful, lost := cm.VerifyAnchors(original, compressed)
	if faithful {
		t.Error("expected anchors to be detected as lost")
	}
	if lost == "" {
		t.Error("expected non-empty lost anchor name")
	}
}

func TestVerifyAnchors_AllPreserved(t *testing.T) {
	reg := &config.Registry{Providers: make(map[string]*config.ProviderConfig)}
	cm := NewContextManager(reg)

	original := "Goal: Analyze NVDA\nDecisionID: abc-123"
	compressed := "Goal: Analyze NVDA\nDecisionID: abc-123"

	faithful, lost := cm.VerifyAnchors(original, compressed)
	if !faithful {
		t.Errorf("expected anchors preserved, but lost: %s", lost)
	}
}

func TestAudit_CompressionHint_Terse(t *testing.T) {
	reg := &config.Registry{
		Providers: map[string]*config.ProviderConfig{
			"p1": {Provider: "test", MaxContextWindow: 1000, EffectiveContextWindow: 400, TokenLimit: 1500},
		},
	}
	cm := NewContextManager(reg)
	provider := &MockProvider{name: "test"}

	// With "terse" hint, effCtx is halved: 400/2 = 200
	// compressibleBudget = 200 - 0 - 0 = 200
	// compressibleBudget/2 = 100
	// Need volatile > 100 but <= 200 for LevelLight
	// 150 tokens = 600 chars
	req := &schemas.CompleteRequest{
		System:           "short",
		User:             strings.Repeat("u", 600), // 150 tokens
		CompressionHint:  "terse",
	}
	res, err := cm.Audit(context.Background(), provider, req)
	if err != nil {
		t.Fatalf("Audit failed: %v", err)
	}
	// With terse, 150 tokens > 100 (budget/2) → LevelLight
	// Without terse, 150 tokens < 200 (budget/2=200) → LevelNone
	if res.Decision != LevelLight {
		t.Errorf("expected LevelLight with terse hint, got %v (action: %s)", res.Decision, res.ActionTaken)
	}
}

func TestAudit_CompressionHint_Verbose(t *testing.T) {
	reg := &config.Registry{
		Providers: map[string]*config.ProviderConfig{
			"p1": {Provider: "test", MaxContextWindow: 1000, EffectiveContextWindow: 400, TokenLimit: 1500},
		},
	}
	cm := NewContextManager(reg)
	provider := &MockProvider{name: "test"}

	// With "verbose" hint, effCtx is scaled by 3/2: 400*3/2 = 600
	// compressibleBudget = 600 - 0 - 0 = 600
	// compressibleBudget/2 = 300
	// 250 tokens would be LevelLight without verbose (250 > 200=budget/2)
	// but with verbose, 250 < 300 (budget/2) → LevelNone
	req := &schemas.CompleteRequest{
		System:           "short",
		User:             strings.Repeat("u", 1000), // 250 tokens
		CompressionHint:  "verbose",
	}
	res, err := cm.Audit(context.Background(), provider, req)
	if err != nil {
		t.Fatalf("Audit failed: %v", err)
	}
	if res.Decision != LevelNone {
		t.Errorf("expected LevelNone with verbose hint for 250 tokens, got %v (action: %s)", res.Decision, res.ActionTaken)
	}
}

func TestAudit_OutputBudgetPressure(t *testing.T) {
	reg := &config.Registry{
		Providers: map[string]*config.ProviderConfig{
			"p1": {Provider: "test", MaxContextWindow: 1000, EffectiveContextWindow: 800, TokenLimit: 1500},
		},
	}
	cm := NewContextManager(reg)
	provider := &MockProvider{name: "test"}

	// totalTokens <= maxCtx (1000), but totalTokens > effectiveMaxCtx - maxTokens
	// effectiveMaxCtx = 1000 (reserve skipped since 4096 > 1000)
	// maxTokens = 300, inputCap = 1000 - 300 = 700
	// Need totalTokens > 700 but <= 1000, with volatile > 0
	// 800 tokens = 3200 chars
	req := &schemas.CompleteRequest{
		System:    "short",
		User:      strings.Repeat("u", 3200), // 800 tokens
		MaxTokens: 300,
	}
	res, err := cm.Audit(context.Background(), provider, req)
	if err != nil {
		t.Fatalf("Audit failed: %v", err)
	}
	if res.Decision != LevelAggressive {
		t.Errorf("expected LevelAggressive (OUTPUT_BUDGET_PRESSURE), got %v (action: %s)", res.Decision, res.ActionTaken)
	}
	if res.ActionTaken != "OUTPUT_BUDGET_PRESSURE" {
		t.Errorf("expected OUTPUT_BUDGET_PRESSURE, got %s", res.ActionTaken)
	}
}

func TestAudit_EmptyRequest(t *testing.T) {
	reg := &config.Registry{
		Providers: map[string]*config.ProviderConfig{
			"p1": {Provider: "test", MaxContextWindow: 1000, EffectiveContextWindow: 500, TokenLimit: 1200},
		},
	}
	cm := NewContextManager(reg)
	provider := &MockProvider{name: "test"}

	req := &schemas.CompleteRequest{}
	res, err := cm.Audit(context.Background(), provider, req)
	if err != nil {
		t.Fatalf("Audit failed: %v", err)
	}
	if res.Decision != LevelNone {
		t.Errorf("expected LevelNone for empty request, got %v", res.Decision)
	}
	if res.ActionTaken != "PASS" {
		t.Errorf("expected PASS, got %s", res.ActionTaken)
	}
}
