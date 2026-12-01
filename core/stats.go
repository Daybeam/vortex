package core

import (
	"github.com/daybeam/vortex/pkg/observability"
	"sync"
)

// UsageStats tracks token consumption across different models.
//
// audit NOTE (2026-11-21): All maps share a single sync.RWMutex. This is
// safe and sufficient because RecordUsage/RecordEmbedding are each called
// from a single site, once per LLM/embedding response completion (not per
// token or per request). The lock is held for microseconds per call, so
// even with 50 concurrent completions the worst-case wait is negligible
// compared to the seconds-long API round-trip. If profiling ever shows
// mutex contention here (e.g., >1000 concurrent completions), switch to
// per-model sharded counters or sync.Map[Model]*atomic.Int64.
type UsageStats struct {
	Mu               sync.RWMutex
	TotalTokens      map[string]int64 `json:"total_tokens"`
	PromptTokens     map[string]int64 `json:"prompt_tokens"`
	CompletionTokens map[string]int64 `json:"completion_tokens"`
	CacheWriteTokens map[string]int64 `json:"cache_write_tokens"`
	CacheReadTokens  map[string]int64 `json:"cache_read_tokens"`
	ToolCalls        map[string]int64 `json:"tool_calls"`
	// EmbeddingInputTokens / EmbeddingCalls track embedding-model usage
	// (ADDED 2026-10-12). Embeddings have no completion tokens -- only the
	// embedded text's input cost -- so they live in their own ledger
	// instead of the chat-model maps above.
	EmbeddingInputTokens map[string]int64 `json:"embedding_input_tokens"`
	EmbeddingCalls       map[string]int64 `json:"embedding_calls"`
}

var globalStats = &UsageStats{
	TotalTokens:          make(map[string]int64),
	PromptTokens:         make(map[string]int64),
	CompletionTokens:     make(map[string]int64),
	CacheWriteTokens:     make(map[string]int64),
	CacheReadTokens:      make(map[string]int64),
	ToolCalls:            make(map[string]int64),
	EmbeddingInputTokens: make(map[string]int64),
	EmbeddingCalls:       make(map[string]int64),
}

func GetGlobalStats() *UsageStats {
	return globalStats
}

func (s *UsageStats) RecordUsage(provider, model string, prompt, completion int, toolCalls int, cacheWrite, cacheRead int) {
	s.Mu.Lock()
	defer s.Mu.Unlock()

	// Track by model
	s.PromptTokens[model] += int64(prompt)
	s.CompletionTokens[model] += int64(completion)
	s.CacheWriteTokens[model] += int64(cacheWrite)
	s.CacheReadTokens[model] += int64(cacheRead)
	s.TotalTokens[model] += int64(prompt + completion)
	s.ToolCalls[model] += int64(toolCalls)

	// Track by provider if different from model
	if provider != "" && provider != model {
		s.PromptTokens[provider] += int64(prompt)
		s.CompletionTokens[provider] += int64(completion)
		s.CacheWriteTokens[provider] += int64(cacheWrite)
		s.CacheReadTokens[provider] += int64(cacheRead)
		s.TotalTokens[provider] += int64(prompt + completion)
		s.ToolCalls[provider] += int64(toolCalls)
	}
}

// RecordEmbedding tracks embedding-model input token consumption
// (ADDED 2026-10-12). Mirrors RecordUsage's by-model + by-provider
// tracking so the /api/usage ledger can break costs down per provider.
func (s *UsageStats) RecordEmbedding(provider, model string, inputTokens int) {
	if model == "" && provider == "" {
		return
	}
	s.Mu.Lock()
	defer s.Mu.Unlock()

	if model != "" {
		s.EmbeddingInputTokens[model] += int64(inputTokens)
		s.EmbeddingCalls[model]++
	}
	if provider != "" && provider != model {
		s.EmbeddingInputTokens[provider] += int64(inputTokens)
		s.EmbeddingCalls[provider]++
	}
}

func (s *UsageStats) GetSnapshot() map[string]any {
	// audit FIX 2026-11-30: move observability.GetGlobalMetrics().GetSnapshot()
	// outside the RLock — it has no dependency on UsageStats state and was
	// unnecessarily extending the read-lock hold time.
	s.Mu.RLock()
	snapshot := make(map[string]any)
	for model, total := range s.TotalTokens {
		snapshot[model] = map[string]any{
			"total_tokens":      total,
			"prompt_tokens":     s.PromptTokens[model],
			"completion_tokens": s.CompletionTokens[model],
			"cache_write":       s.CacheWriteTokens[model],
			"cache_read":        s.CacheReadTokens[model],
			"tool_calls":        s.ToolCalls[model],
		}
	}

	embedding := make(map[string]any)
	for model, tokens := range s.EmbeddingInputTokens {
		embedding[model] = map[string]any{
			"input_tokens": tokens,
			"calls":        s.EmbeddingCalls[model],
		}
	}
	s.Mu.RUnlock()

	// Observability metrics — no dependency on UsageStats lock state.
	metrics := observability.GetGlobalMetrics().GetSnapshot()
	for k, v := range metrics {
		snapshot["_observability_"+k] = v
	}
	snapshot["_embedding"] = embedding

	return snapshot
}
