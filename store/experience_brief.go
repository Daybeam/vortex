package store

import (
	"context"
	"fmt"
	"os"
	"runtime/debug"

	"github.com/daybeam/vortex/pkg/interfaces"
	"github.com/daybeam/vortex/schemas"
	"log"
	"sort"
	"strings"
	"time"
)

func (es *ExperienceStore) GetOrchestrationBrief(ctx context.Context, skillIDs []string) map[string]any {
	// audit CRIT-1 (2026-10-08): removed outer es.Mu.RLock() — it caused a nested
	// RLock self-deadlock because QuerySimilarPatterns/QuerySkillRecommendationsBatch/
	// GetEnvironmentAlerts each re-acquire es.Mu.RLock() on the same RWMutex.
	// Each sub-method manages its own locking; we only need a narrow scope for RoleProfiles.
	res := make(map[string]any)
	patterns := es.QuerySimilarPatterns(ctx, skillIDs, 3)

	// LlamaIndex-inspired Recursive Retrieval:
	// If a pattern references a previous TaskID, load its execution details to enrich context.
	enrichedPatterns := make([]map[string]any, 0)
	for _, p := range patterns {
		pDict := map[string]any{
			"pattern_id":     p.ID,
			"task_id":        p.TaskID,
			"task_type":      p.TaskType,
			"step_sequence":  p.StepSequence,
			"sample_count":   p.SampleCount,
			"avg_confidence": p.AvgConfidence,
			"match_score":    p.MatchScore,
		}
		if p.TaskID != "" && es.taskStore != nil {
			pDict["has_linked_context"] = true
			pDict["source_task_id"] = p.TaskID
		}
		enrichedPatterns = append(enrichedPatterns, pDict)
	}

	res["similar_patterns"] = enrichedPatterns

	// Populate Role Advice — narrow RLock scope (audit CRIT-1).
	roleAdvice := make(map[string]any)
	es.Mu.RLock()
	for _, rp := range es.RoleProfiles {
		if rp.TotalRuns < 2 {
			continue
		}
		advice := map[string]any{
			"total_runs":               rp.TotalRuns,
			"success_rate":             float64(rp.SuccessCount) / float64(rp.TotalRuns),
			"avg_confidence":           rp.AvgConfidence,
			"recommended_skill_combos": rp.HighConfidenceSkillCombos,
			"common_missing_context":   rp.CommonMissingContext,
		}
		roleAdvice[rp.RoleID] = advice
	}
	es.Mu.RUnlock()
	res["role_advice"] = roleAdvice

	// Populate Skill Recommendations by Capability
	skillRecs := make(map[string]any)
	capabilities := make(map[string]bool)
	for _, p := range patterns {
		for _, step := range p.StepSequence {
			if cap, ok := step["capability"].(string); ok {
				capabilities[cap] = true
			}
		}
	}
	for _, sid := range skillIDs {
		capabilities[sid] = true // treat skillIDs as capability seeds if provided
	}

	// audit H-3: use batch method — single RLock + single pass over
	// SkillAffinities, instead of N separate calls with N lock cycles.
	capsList := make([]string, 0, len(capabilities))
	for cap := range capabilities {
		capsList = append(capsList, cap)
	}
	batchRecs := es.QuerySkillRecommendationsBatch(ctx, capsList, 0.8)
	for cap, recs := range batchRecs {
		skillRecs[cap] = recs
	}
	res["skill_recommendations_by_capability"] = skillRecs

	alerts := es.GetEnvironmentAlerts(ctx)
	if len(alerts) > 0 {
		res["infrastructure_alerts"] = alerts
	}

	return res
}

func (es *ExperienceStore) RecordEnvironmentIssue(ctx context.Context, cmd string, message string) error {
	es.Mu.Lock()
	defer es.Mu.Unlock()

	issue, ok := es.EnvironmentIssues[cmd]
	if !ok {
		issue = &EnvironmentIssue{
			Command: cmd,
		}
		es.EnvironmentIssues[cmd] = issue
	}
	issue.Message = message
	issue.Count++
	issue.LastSeen = time.Now()
	issue.IsResolved = false

	return nil
}

// Reindex re-embeds all TaskPatterns using the given provider+model.
// Intended for bulk re-embedding when the embedding model changes, but
// as of 2026-09-06 has zero call sites in core/ or tools/. The function
// was previously exposed via admin.reindex_memory (now consolidated
// into orchestrator_invoke). It remains in the interface for future
// admin re-embedding tool wiring.
func (es *ExperienceStore) Reindex(ctx context.Context, provider interfaces.Provider, modelID string) error {
	// audit P-1: previously held es.Mu.Lock (write lock) across the entire
	// loop including provider.Embed network calls, blocking every reader and
	// writer for the full duration (1K patterns × 200ms = 200s lockout).
	// Also fixed latent deadlock: PersistAll acquires RLock which deadlocks
	// while Lock is held by the same goroutine. Reindex has zero call sites
	// today, so this was never triggered — but the fix prevents future hangs.

	// Phase 1: snapshot patterns needing re-index under write lock.
	type reindexItem struct {
		id   string
		text string
	}
	es.Mu.Lock()
	total := len(es.TaskPatterns)
	var items []reindexItem
	for id, p := range es.TaskPatterns {
		if p.EmbeddingModel == modelID && len(p.Embedding) > 0 {
			continue
		}
		text := p.SourceText
		if text == "" {
			text = p.TaskType // fallback
		}
		items = append(items, reindexItem{id: id, text: text})
	}
	es.Mu.Unlock()

	// Phase 2: embed outside lock (network calls).
	type reindexResult struct {
		id   string
		emb  []float32
		text string
	}
	var results []reindexResult
	for _, item := range items {
		emb, err := provider.Embed(ctx, item.text)
		if err != nil {
			log.Printf("[ExperienceStore] Failed to re-index pattern %s: %v", item.id, err)
			continue
		}
		results = append(results, reindexResult{id: item.id, emb: emb, text: item.text})
	}

	// Phase 3: write results back under write lock.
	count := 0
	es.Mu.Lock()
	for _, r := range results {
		p, ok := es.TaskPatterns[r.id]
		if !ok {
			continue // pattern was deleted concurrently
		}
		p.Embedding = r.emb
		p.EmbeddingModel = modelID
		if p.SourceText == "" {
			p.SourceText = r.text
		}
		es.TaskPatterns[r.id] = p
		count++
	}
	es.Mu.Unlock()

	log.Printf("[ExperienceStore] Re-indexing complete. Migrated %d/%d patterns to %s", count, total, modelID)
	return es.PersistAll(ctx)
}

func (es *ExperienceStore) updateRoleAffinityLocked(roleID, taskType string, success bool) {
	if es.RoleAffinities == nil {
		es.RoleAffinities = make(map[string]map[string]float64)
	}
	if es.RoleAffinities[roleID] == nil {
		es.RoleAffinities[roleID] = make(map[string]float64)
	}

	current, ok := es.RoleAffinities[roleID][taskType]
	if !ok {
		current = 0.5 // Start with neutral affinity
	}

	if success {
		// Increment affinity
		current += 0.05
		if current > 1.0 {
			current = 1.0
		}
	} else {
		// Decrement affinity
		current -= 0.02
		if current < 0 {
			current = 0
		}
	}
	es.RoleAffinities[roleID][taskType] = round2(current)
}

func (es *ExperienceStore) QueryRoleAffinity(ctx context.Context, roleID, taskType string) float64 {
	// Defense-in-depth nil-receiver guard (playbook addendum, consistent with
	// QueryRelevantSkills/QuerySkillsBySignal). Neutral default matches the
	// existing "no data yet" return value below.
	if es == nil {
		return 0.5
	}
	es.Mu.RLock()
	defer es.Mu.RUnlock()

	if es.RoleAffinities == nil || es.RoleAffinities[roleID] == nil {
		return 0.5 // Neutral default
	}
	score, ok := es.RoleAffinities[roleID][taskType]
	if !ok {
		return 0.5
	}
	return score
}

// GetEnvironmentAlerts returns unresolved environment issues seen in the
// last 24 hours. Intended for the health dashboard / admin telemetry, but
// as of 2026-09-06 has zero call sites in core/ or tools/. It remains in
// the interface for future admin tool or dashboard wiring.
func (es *ExperienceStore) GetEnvironmentAlerts(ctx context.Context) map[string]any {
	es.Mu.RLock()
	defer es.Mu.RUnlock()

	alerts := make(map[string]any)
	for cmd, issue := range es.EnvironmentIssues {
		if !issue.IsResolved && time.Since(issue.LastSeen) < 24*time.Hour {
			alerts[cmd] = map[string]any{
				"message":   issue.Message,
				"count":     issue.Count,
				"last_seen": issue.LastSeen,
			}
		}
	}
	return alerts
}

func (s *ExperienceStore) UpsertDecisionPrecedent(ctx context.Context, node *schemas.DecisionNode) error {
	if node == nil || node.ID == "" {
		return nil
	}

	s.Mu.Lock()
	if s.DecisionPrecedents == nil {
		s.DecisionPrecedents = make(map[string]*schemas.DecisionNode)
	}
	s.DecisionPrecedents[node.ID] = node
	cli := s.embeddingClient
	s.Mu.Unlock()

	// Async embedding if client available
	if cli != nil && len(node.Embedding) == 0 && node.Reasoning != "" {
		// audit M13: track with embeddingWg so PersistAll waits for the
		// embedding before snapshotting (DB-audit P1 timing fix).
		s.embeddingWg.Add(1)
		go func() {
			defer func() {
				if r := recover(); r != nil {
					fmt.Fprintf(os.Stderr, "[experience-brief] goroutine panic: %v\n%s", r, debug.Stack())
				}
			}()
			defer s.embeddingWg.Done()
			parent := s.lifecycleCtx
			if parent == nil {
				parent = context.Background()
			}
			ctx, cancel := context.WithTimeout(parent, 10*time.Second)
			defer cancel()
			emb, model, err := cli.EmbedWithModel(ctx, node.Reasoning)
			if err == nil {
				s.Mu.Lock()
				if n, ok := s.DecisionPrecedents[node.ID]; ok {
					n.Embedding = emb
					n.EmbeddingModel = model
				}
				s.Mu.Unlock()
			}
		}()
	}

	return nil
}

func (s *ExperienceStore) QueryDecisionPrecedents(ctx context.Context, intent string, limit int) []*schemas.DecisionNode {
	s.Mu.RLock()
	cli := s.embeddingClient
	precedents := make([]*schemas.DecisionNode, 0, len(s.DecisionPrecedents))
	for _, p := range s.DecisionPrecedents {
		precedents = append(precedents, p)
	}
	s.Mu.RUnlock()

	if cli == nil || intent == "" || len(precedents) == 0 {
		return nil
	}

	// Embed the intent
	emb, _, err := cli.EmbedWithModel(ctx, intent)
	if err != nil {
		return nil
	}

	type ScoredNode struct {
		Node  *schemas.DecisionNode
		Score float64
	}
	var scored []ScoredNode

	for _, p := range precedents {
		if len(p.Embedding) > 0 {
			score := cosineSimilarity(emb, p.Embedding)
			if score > 0.7 { // High threshold for precedents
				// Confidence-weighted ranking (memory tiering gap B, 2026-10-23):
				// high-confidence precedents rank above low-confidence ones at
				// similar semantic relevance. conf=0 → 0.5× weight, conf=1 → 1.0×.
				// The threshold stays on raw cosine so recall is unaffected.
				confWeight := 0.5 + 0.5*p.Confidence
				scored = append(scored, ScoredNode{Node: p, Score: score * confWeight})
			}
		}
	}

	// Sort by score descending
	sort.Slice(scored, func(i, j int) bool {
		return scored[i].Score > scored[j].Score
	})

	if len(scored) > limit {
		scored = scored[:limit]
	}

	result := make([]*schemas.DecisionNode, len(scored))
	for i, s := range scored {
		result[i] = s.Node
	}
	return result
}

// QueryRelevantAntiPatterns returns anti-pattern precedents whose AntiPattern,
// Symptom, or CorrectPattern text contains any of the keywords extracted from
// the task intent. Ordered by confidence, capped by limit. Used by
// buildSystemPrompt to surface historical pitfalls to subagents in the
// ProtectedZone (zero-compression).
func (es *ExperienceStore) QueryRelevantAntiPatterns(intent string, limit int) []AntiPatternPrecedent {
	if es.AntiPatternStore == nil || intent == "" {
		return nil
	}

	words := strings.Fields(strings.ToLower(intent))
	for _, keyword := range words {
		if len(keyword) < 4 {
			continue
		}
		results := es.AntiPatternStore.QueryByKeyword(keyword, limit)
		if len(results) > 0 {
			// Belief receipts (MEMORY_BELIEF_RECEIPTS P-B): the returned precedents
			// were hit by retrieval — refresh LastSeen (and persist via the store's
			// backend) instead of discarding the evidence.
			es.touchAntiPatternHits(results)
			return results
		}
	}

	// FIX (2026-09-15): removed TopConfidence fallback. Previously, when no
	// keywords from the task intent matched any stored anti-pattern, this
	// returned the globally highest-confidence anti-patterns regardless of
	// relevance — causing cross-task/cross-domain pollution where an
	// anti-pattern from one project (e.g. "don't use raw SQL") would be
	// injected into an unrelated task that shares no keywords with it. Now
	// returns nil: if no keywords match, the anti-pattern is not relevant.
	return nil
}

// touchAntiPatternHits writes a retrieval hit back to the matched anti-pattern
// precedents (MEMORY_BELIEF_RECEIPTS P-B). Best-effort and bounded: the hit list
// is the query's result page. The returned copies are refreshed too, so callers
// reading LastSeen see the hit they just earned.
func (es *ExperienceStore) touchAntiPatternHits(results []AntiPatternPrecedent) {
	ids := make([]string, 0, len(results))
	for _, p := range results {
		if p.ID != "" {
			ids = append(ids, p.ID)
		}
	}
	if len(ids) == 0 {
		return
	}
	now := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	es.AntiPatternStore.TouchLastSeen(ctx, ids, now)
	for i := range results {
		if results[i].ID != "" {
			results[i].LastSeen = now
		}
	}
}
