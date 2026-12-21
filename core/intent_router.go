package core

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/daybeam/vortex/config"
	"github.com/daybeam/vortex/core/sop"
	"github.com/daybeam/vortex/schemas"
)

// EmbeddingClient defines the interface for generating text embeddings.
type EmbeddingClient interface {
	Embed(ctx context.Context, text string) ([]float32, error)
}

// IntentRouter handles semantic routing of user input to SOPs with concurrency racing,
// caching, config hot-reloading, and graceful degradation (fallback to keyword matching).
type IntentRouter struct {
	mu          sync.RWMutex
	embeddings  map[string][]float32 // SOP ID -> embedding vector
	sopVersions map[string]string    // SOP ID -> version/hash tracking for hot-reload
	embedClient EmbeddingClient
	wg          sync.WaitGroup // audit FIX 2026-11-24: track RefreshEmbeddingsAsync goroutine
}

type SOPRouteResult struct {
	SOP        *schemas.SOP
	Confidence float64
	MatchMode  string // "semantic_embedding" or "keyword_fallback"
}

func NewIntentRouter(embedClient EmbeddingClient) *IntentRouter {
	return &IntentRouter{
		embeddings:  make(map[string][]float32),
		sopVersions: make(map[string]string),
		embedClient: embedClient,
	}
}

// embeddingWorkers bounds concurrent warm-up requests so a cold cache fills in
// parallel without flooding the embedding provider.
const embeddingWorkers = 4

// RefreshEmbeddingsAsync warms the SOP vector cache in the background. Startup
// must not block on provider latency: each cold SOP costs up to the 3s embed
// timeout, and Route already degrades to keyword matching while the cache is
// empty.
//
// The ctx parameter should be a lifecycle context so the goroutine exits on
// shutdown. A 5-minute timeout bounds the goroutine so a hung embedding
// provider cannot leak it indefinitely (audit F-5).
func (r *IntentRouter) RefreshEmbeddingsAsync(ctx context.Context, reg *config.Registry) {
	if r.embedClient == nil || reg == nil {
		return
	}
	refreshCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	r.wg.Add(1) // audit FIX 2026-11-24: track goroutine so Wait() can drain it
	go func() {
		defer r.wg.Done()
		defer cancel()
		defer func() {
			if rec := recover(); rec != nil {
				fmt.Fprintf(os.Stderr, "[intent-router] RefreshEmbeddingsAsync panic: %v\n%s", rec, debug.Stack())
			}
		}()
		r.RefreshEmbeddings(refreshCtx, reg)
	}()
}

// Wait blocks until the RefreshEmbeddingsAsync goroutine has finished.
// Call from the engine's Stop() path to prevent goroutine leaks on shutdown.
func (r *IntentRouter) Wait() {
	r.wg.Wait()
}

// RefreshEmbeddings updates SOP vector cache incrementally on reload.
// Network I/O (embedding generation) is performed outside the lock to avoid
// blocking concurrent Route callers.
func (r *IntentRouter) RefreshEmbeddings(ctx context.Context, reg *config.Registry) {
	if r.embedClient == nil || reg == nil {
		return
	}

	reg.Mu.RLock()
	sopsCopy := make(map[string]*schemas.SOP, len(reg.SOPs))
	for k, v := range reg.SOPs {
		sopsCopy[k] = v
	}
	reg.Mu.RUnlock()

	// Step 1: Under read lock, identify which SOPs need re-embedding.
	type pendingEmbed struct {
		id         string
		versionKey string
		text       string
	}
	var pending []pendingEmbed

	r.mu.RLock()
	for id, sop := range sopsCopy {
		if sop == nil {
			continue
		}
		versionKey := sop.Version + "_" + strconv.Itoa(len(sop.Description))
		if r.sopVersions[id] == versionKey && r.embeddings[id] != nil {
			continue // Unchanged, skip re-embedding
		}

		// M-7 (2026-10-04): Use strings.Builder instead of repeated += allocation.
		var sb strings.Builder
		sb.WriteString("[SOP:")
		sb.WriteString(id)
		sb.WriteString("] ")
		sb.WriteString(sop.Description)
		sb.WriteByte(' ')
		for _, trigger := range sop.Triggers {
			for _, kw := range trigger.Keywords {
				sb.WriteString(kw)
				sb.WriteByte(' ')
			}
		}
		for _, t := range sop.TypicalTasks {
			sb.WriteString(t)
			sb.WriteByte(' ')
		}
		for _, tag := range sop.Tags {
			sb.WriteString(tag)
			sb.WriteByte(' ')
		}
		pending = append(pending, pendingEmbed{id: id, versionKey: versionKey, text: sb.String()})
	}
	r.mu.RUnlock()

	// Step 2: Compute embeddings outside any lock (network I/O). A cold cache
	// can hold dozens of SOPs; run a bounded worker pool so one slow provider
	// call does not serialize the whole warm-up.
	type embedResult struct {
		id         string
		versionKey string
		vec        []float32
	}
	var results []embedResult
	if len(pending) > 0 {
		var resultsMu sync.Mutex
		var wg sync.WaitGroup
		sem := make(chan struct{}, embeddingWorkers)
		for _, p := range pending {
			wg.Add(1)
			go func(p pendingEmbed) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				embedCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
				defer cancel()
				if vec, err := r.embedClient.Embed(embedCtx, p.text); err == nil && len(vec) > 0 {
					resultsMu.Lock()
					results = append(results, embedResult{id: p.id, versionKey: p.versionKey, vec: vec})
					resultsMu.Unlock()
				}
			}(p)
		}
		wg.Wait()
	}

	// Step 3: Batch-update maps under a short write lock.
	if len(results) > 0 {
		r.mu.Lock()
		for _, res := range results {
			r.embeddings[res.id] = res.vec
			r.sopVersions[res.id] = res.versionKey
		}
		r.mu.Unlock()
	}
}

// Route matches user input against available SOPs using concurrency racing (embedding vs keyword)
// and handles graceful degradation when embedding service is unavailable or confidence is low.
func (r *IntentRouter) Route(ctx context.Context, reg *config.Registry, userInput string, maxResults int) ([]SOPRouteResult, error) {
	if reg == nil || userInput == "" {
		return nil, errors.New("invalid registry or empty user input")
	}

	type raceResult struct {
		results []SOPRouteResult
		err     error
	}

	embedChan := make(chan raceResult, 1)
	keywordChan := make(chan raceResult, 1)

	// Race 1: Semantic Embedding Matching
	go func() {
		defer func() {
			if r := recover(); r != nil {
				fmt.Fprintf(os.Stderr, "[intent-router] goroutine panic: %v\n%s", r, debug.Stack())
			}
		}()
		r.mu.RLock()
		hasClient := r.embedClient != nil
		hasEmbeddings := len(r.embeddings) > 0
		r.mu.RUnlock()

		if !hasClient || !hasEmbeddings {
			embedChan <- raceResult{err: errors.New("embedding client or cache not ready")}
			return
		}

		embedCtx, cancel := context.WithTimeout(ctx, 1200*time.Millisecond) // Fast timeout for race
		defer cancel()

		userVec, err := r.embedClient.Embed(embedCtx, userInput)
		if err != nil || len(userVec) == 0 {
			embedChan <- raceResult{err: errors.New("failed to embed user input")}
			return
		}

		reg.Mu.RLock()
		sopsCopy := make(map[string]*schemas.SOP, len(reg.SOPs))
		for k, v := range reg.SOPs {
			sopsCopy[k] = v
		}
		reg.Mu.RUnlock()

		r.mu.RLock()
		type scoredSOP struct {
			sop        *schemas.SOP
			confidence float64
		}
		var scored []scoredSOP

		for id, vec := range r.embeddings {
			if sop, exists := sopsCopy[id]; exists && sop != nil {
				sim := cosineSimilarity(userVec, vec)
				if sim >= 0.45 { // Confidence threshold
					scored = append(scored, scoredSOP{sop: sop, confidence: sim})
				}
			}
		}
		r.mu.RUnlock()

		if len(scored) == 0 {
			embedChan <- raceResult{err: errors.New("no semantic matches above confidence threshold")}
			return
		}

		// Sort by confidence descending (audit: was O(N²) bubble sort → sort.Slice)
		sort.Slice(scored, func(i, j int) bool {
			return scored[i].confidence > scored[j].confidence
		})

		var res []SOPRouteResult
		for i, s := range scored {
			if i >= maxResults {
				break
			}
			res = append(res, SOPRouteResult{
				SOP:        s.sop,
				Confidence: s.confidence,
				MatchMode:  "semantic_embedding",
			})
		}
		embedChan <- raceResult{results: res}
	}()

	// Race 2: Keyword Fallback (Instant & Reliable)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				fmt.Fprintf(os.Stderr, "[intent-router] goroutine panic: %v\n%s", r, debug.Stack())
			}
		}()
		if ctx.Err() != nil {
			keywordChan <- raceResult{err: ctx.Err()}
			return
		}
		candidates := sop.MatchSOPCandidates(reg, userInput, maxResults)
		if ctx.Err() != nil {
			keywordChan <- raceResult{err: ctx.Err()}
			return
		}
		if len(candidates) == 0 {
			keywordChan <- raceResult{err: errors.New("no keyword matches")}
			return
		}
		var res []SOPRouteResult
		for _, c := range candidates {
			res = append(res, SOPRouteResult{
				SOP:        c.SOP,
				Confidence: float64(c.Hits) / 10.0, // Normalized pseudo-confidence
				MatchMode:  "keyword_fallback",
			})
		}
		keywordChan <- raceResult{results: res}
	}()

	// Concurrency select race logic
	select {
	case embRes := <-embedChan:
		if embRes.err == nil && len(embRes.results) > 0 {
			return embRes.results, nil
		}
		// Fallback to keyword if embedding failed
		select {
		case kwRes := <-keywordChan:
			if kwRes.err == nil {
				return kwRes.results, nil
			}
			return nil, embRes.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	case kwRes := <-keywordChan:
		// If keyword finished first, give a brief window for embedding to attempt superior match
		// audit P-8: use NewTimer + Stop instead of time.After to avoid timer leak.
		timer := time.NewTimer(250 * time.Millisecond)
		// FIX (eval, 2026-10-13): track whether the embedding racer already
		// delivered inside the window below. The previous code re-waited on
		// embedChan at the tail select — but the racer sends at most ONE value
		// ever, so if it already delivered (the common no-client case), that
		// channel is permanently drained and the tail select blocks forever
		// (the MCP tool-call ctx is never cancelled). Symptom: orchestrator_
		// submit_task hangs ~50% of runs (outer select picks ready cases at
		// random) whenever keyword matching finds no SOP candidates.
		var embRes raceResult
		var embSeen bool
		select {
		case embRes = <-embedChan:
			embSeen = true
			timer.Stop()
			if embRes.err == nil && len(embRes.results) > 0 {
				return embRes.results, nil
			}
		case <-timer.C:
		}
		if kwRes.err == nil {
			return kwRes.results, nil
		}
		if embSeen {
			// Embedding already reported inside the window — never re-wait.
			return nil, kwRes.err
		}
		select {
		case embRes := <-embedChan:
			if embRes.err == nil {
				return embRes.results, nil
			}
			return nil, kwRes.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func cosineSimilarity(a, b []float32) float64 {
	if len(a) != len(b) || len(a) == 0 {
		return 0
	}
	var dot, normA, normB float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
		normA += float64(a[i]) * float64(a[i])
		normB += float64(b[i]) * float64(b[i])
	}
	if normA == 0 || normB == 0 {
		return 0
	}
	return dot / (math.Sqrt(normA) * math.Sqrt(normB))
}
