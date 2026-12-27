package core

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/daybeam/vortex/core/redact"
	"github.com/daybeam/vortex/pkg/search"
)

// MemoryScope classifies the visibility tier of a MemoryItem (memory tiering
// gap A, 2026-10-23). Items with team/global scope are shared across tasks;
// items with task/project scope are isolated to their TaskID.
type MemoryScope string

const (
	ScopeTask    MemoryScope = "task"    // current task context (filtered by TaskID)
	ScopeProject MemoryScope = "project" // project-level business knowledge (cross-task within one ProjectID)
	ScopeTeam    MemoryScope = "team"    // team conventions/standards (cross-task shared)
	ScopeGlobal  MemoryScope = "global"  // globally universal (cross-task shared, = existing behavior for shared items)
)

// MemoryItem is the minimal hot-data unit persisted to disk.
// One item = one ContextNode + its GlobalWorkspace sources + embedding.
type MemoryItem struct {
	TaskID         string     `json:"task_id"`
	ProjectID      string     `json:"project_id,omitempty"` // project space; enables ScopeProject cross-task recall
	NodeID         string     `json:"node_id"`
	ParentID       string     `json:"parent_id,omitempty"`
	Intent         string     `json:"intent"`
	Goal           string     `json:"goal,omitempty"`
	Summary        string     `json:"summary,omitempty"`
	StepIDs        []string   `json:"step_ids"`
	SourceKeys     []string   `json:"source_keys,omitempty"` // GlobalWorkspace keys that fed this node
	Embedding      []float32  `json:"embedding,omitempty"`
	EmbeddingModel string     `json:"embedding_model,omitempty"`
	Timestamp      time.Time  `json:"timestamp"`
	TTL            *time.Time `json:"ttl,omitempty"` // auto-expiry for staged data
	Checksum       string     `json:"checksum,omitempty"`
	// Fact-level graph edges for 1-hop semantic traversal during recall.
	// See docs/completed/search_adaption_design.md §2.3.
	CausalLinks []string `json:"causal_links,omitempty"` // node IDs of causally related items
	EntityLinks []string `json:"entity_links,omitempty"` // node IDs of entity-co-occurrence items
	// Self-healing §1: SupersededBy state chain. When a new fact overturns an
	// older conclusion, the older item's Status is set to "superseded" and
	// SupersededBy points to the newer item's NodeID. SearchWithOptions filters
	// out superseded/stale items so contradictory facts aren't recalled together.
	Status       string `json:"status,omitempty"`        // "", "active", "superseded", "stale"
	SupersededBy string `json:"superseded_by,omitempty"` // NodeID of the replacing item
	// MemoryScope tier (memory tiering gap A, 2026-10-23): classifies whether
	// this item is task-scoped, project-scoped, team-shared, or global.
	// Empty = legacy behavior (filtered by TaskID, same as ScopeTask).
	Scope MemoryScope `json:"scope,omitempty"`
	// Pinned exempts the item from the TTL sweep.
	//
	// P6 gave chat turns a TTL, which is right for turns and wrong for anything a
	// later turn must still obey: "do not use git checkout in this repo" cannot
	// expire 90 days after it was said. Pinning says that explicitly instead of
	// relying on the absence of a TTL, because a future pass that sets a TTL on
	// everything would then silently un-pin it.
	//
	// Scope of the exemption: TTL only. DeleteByScope still deletes pinned items, so
	// /forget and session deletion remain an escape hatch.
	Pinned bool `json:"pinned,omitempty"`
	// AppliesTo marks a constraint: what action it governs, as "tool:substring"
	// (e.g. "execute_code:git checkout"). Empty for ordinary memory.
	//
	// A compact predicate rather than free-form scope: the read side must be able to
	// match it against a concrete tool call, and a semantic description ("be careful
	// with git") cannot be matched deterministically. See
	// docs/completed/CHAT_LONG_CONTEXT_SEGMENTS_AND_FIDELITY.md §P4.
	//
	// Derived from Constraint below and kept as the flat key the supersede path
	// compares on, so two instructions about the same action can retire each other.
	AppliesTo string `json:"applies_to,omitempty"`
	// Constraint is the annotated form of the instruction (§P4): kind, tool, pattern,
	// scope, exceptions, confidence, and the user's own quote. Nil for ordinary memory.
	//
	// Prose cannot be evaluated at execution time without asking a model on every tool
	// call, so it is annotated once — when the user says it — and the execution path
	// only matches.
	Constraint *ConstraintSpec `json:"constraint,omitempty"`
}

const (
	maxInMemoryItems = 10000

	// defaultRRFMaxPerSource caps each search arm before RRF fusion,
	// preventing a noisy BM25 arm from flooding the fusion pool.
	// 0 = no cap. See docs/completed/search_adaption_design.md §2.2.
	defaultRRFMaxPerSource = 50

	// decayHalfLife is the time for a memory item's ranking weight to decay
	// to ~37% (1/e) of its original value (memory tiering gap C, 2026-10-23).
	// 90 days means: 1d→0.989, 30d→0.717, 90d→0.368, 180d→0.135.
	// This preserves traceability (old items are still retrievable, just ranked
	// lower) instead of hard-deleting via TTL.
	decayHalfLife = 90 * 24 * time.Hour
)

// computeDecayWeight returns an exponential decay weight in (0, 1] based on
// the elapsed time since timestamp. Zero-time or future-dated items get 1.0
// (no decay). Used as a ranking multiplier in SearchWithOptions so recent
// memories rank above stale ones at equal semantic relevance.
func computeDecayWeight(timestamp, now time.Time) float64 {
	if timestamp.IsZero() || now.Before(timestamp) {
		return 1.0
	}
	delta := now.Sub(timestamp)
	return math.Exp(-delta.Hours() / decayHalfLife.Hours())
}

// QueryOptions extends Search with optional temporal filtering.
// Zero values mean "no filter" (backward compatible).
// See docs/completed/search_adaption_design.md §2.1.
type QueryOptions struct {
	CreatedAfter  time.Time // only items with Timestamp >= CreatedAfter
	CreatedBefore time.Time // only items with Timestamp <= CreatedBefore
}

// filterByTimeRange removes items outside the [CreatedAfter, CreatedBefore] window.
// Zero-value times are treated as unbounded.
func filterByTimeRange(items []MemoryItem, opts QueryOptions) []MemoryItem {
	if opts.CreatedAfter.IsZero() && opts.CreatedBefore.IsZero() {
		return items
	}
	filtered := make([]MemoryItem, 0, len(items))
	for _, item := range items {
		if !opts.CreatedAfter.IsZero() && item.Timestamp.Before(opts.CreatedAfter) {
			continue
		}
		if !opts.CreatedBefore.IsZero() && item.Timestamp.After(opts.CreatedBefore) {
			continue
		}
		filtered = append(filtered, item)
	}
	return filtered
}

// filterActiveItems removes items whose Status is "superseded" or "stale"
// from the result set (self-healing design §1: SupersededBy state chain).
// Items with empty Status or Status == "active" are kept. This prevents
// contradictory facts from being recalled together when a newer item has
// overturned an older conclusion.
func filterActiveItems(items []MemoryItem) []MemoryItem {
	filtered := make([]MemoryItem, 0, len(items))
	for _, item := range items {
		if item.Status != "superseded" && item.Status != "stale" {
			filtered = append(filtered, item)
		}
	}
	return filtered
}

// AddItemEdge records a fact-level edge between two MemoryItems.
// edgeType is "causal" or "entity". The edge is stored on the from-item's
// link slice and is in-memory only (persisted when the item is next Append-ed).
func (a *ContextArchive) AddItemEdge(fromNodeID, toNodeID, edgeType string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for i := range a.items {
		if a.items[i].NodeID == fromNodeID {
			switch edgeType {
			case "causal":
				a.items[i].CausalLinks = append(a.items[i].CausalLinks, toNodeID)
			case "entity":
				a.items[i].EntityLinks = append(a.items[i].EntityLinks, toNodeID)
			}
			return
		}
	}
}

// expandWithLinkedItems adds 1-hop neighbors from CausalLinks and EntityLinks
// to the result set. Deduplicates by NodeID. Items not found in the archive
// are silently skipped.
func (a *ContextArchive) expandWithLinkedItems(items []MemoryItem) []MemoryItem {
	if len(items) == 0 {
		return items
	}
	// Collect existing node IDs for dedup.
	seen := make(map[string]bool, len(items))
	for _, item := range items {
		seen[item.NodeID] = true
	}
	// Collect linked node IDs.
	var linkedIDs []string
	for _, item := range items {
		linkedIDs = append(linkedIDs, item.CausalLinks...)
		linkedIDs = append(linkedIDs, item.EntityLinks...)
	}
	if len(linkedIDs) == 0 {
		return items
	}
	// Fetch linked items from archive using nodeIndex for O(1) lookup
	// (audit 2026-11-25: was O(m×n) linear scan, now O(m) with index).
	a.mu.RLock()
	expanded := make([]MemoryItem, 0, len(items)+len(linkedIDs))
	expanded = append(expanded, items...)
	for _, id := range linkedIDs {
		if seen[id] {
			continue
		}
		if idx, ok := a.nodeIndex[id]; ok {
			expanded = append(expanded, a.items[idx])
			seen[id] = true
		}
	}
	a.mu.RUnlock()
	return expanded
}

// ContextArchive handles appending and reading MemoryItems.
// Append is sync.WriteFile append; read is incremental.
// Zero-CGO, no SQLite dependency.
type ContextArchive struct {
	mu           sync.RWMutex
	path         string // .jsonl file
	items        []MemoryItem
	nodeIndex    map[string]int     // NodeID → index in items; rebuilt on writes (audit 2026-11-25)
	index        *search.BM25Corpus // lazy-built
	indexMu      sync.RWMutex
	lastOffset   int64           // Last read position in file
	indexDirty   bool            // True if new items appended but index not rebuilt
	ttlPruned    int             // count of items pruned by TTL since start
	lifecycleCtx context.Context // for embedding call cancellation (audit 2026-11-25)
}

func NewContextArchive(path string) *ContextArchive {
	return &ContextArchive{path: path, lifecycleCtx: context.Background()}
}

// SetLifecycleCtx sets the context used to derive timeouts for embedding
// calls inside Search/SearchForest. When the lifecycle context is cancelled
// (e.g. on shutdown), in-flight embedding calls are cancelled too.
// Call this from the engine's startup path, similar to FMCBatchTicker.
func (a *ContextArchive) SetLifecycleCtx(ctx context.Context) {
	a.mu.Lock()
	a.lifecycleCtx = ctx
	a.mu.Unlock()
}

// rebuildNodeIndexLocked rebuilds the NodeID → index map. Caller MUST hold a.mu.
func (a *ContextArchive) rebuildNodeIndexLocked() {
	a.nodeIndex = make(map[string]int, len(a.items))
	for i, item := range a.items {
		a.nodeIndex[item.NodeID] = i
	}
}

// Items returns the in-memory items slice. Read-only callers should treat the
// returned slice as immutable (the archive may mutate it under Lock).
func (a *ContextArchive) Items() []MemoryItem {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.items
}

// Append writes one MemoryItem to disk. Called from scheduler.go after step success.
func (a *ContextArchive) Append(item MemoryItem) error {
	if item.Timestamp.IsZero() {
		item.Timestamp = time.Now()
	}

	// audit M5 (2026-11-05): formerly held mu.Lock across json.Marshal +
	// os.OpenFile + f.Write. Move the marshal (CPU work) outside the lock.
	// The lock is still needed for items/indexDirty/lastOffset consistency
	// with the file write, but the marshal no longer blocks readers.
	// JSON Lines: each item = one line
	data, err := json.Marshal(item)
	if err != nil {
		return err
	}

	// Ensure directory exists before acquiring the lock — MkdirAll is
	// idempotent and doesn't need lock protection. Moving it outside the
	// lock reduces contention on the RWMutex for concurrent readers.
	dir := strings.ReplaceAll(a.path, "\\", "/")
	lastSlash := strings.LastIndex(dir, "/")
	if lastSlash != -1 {
		if mkErr := os.MkdirAll(dir[:lastSlash], 0755); mkErr != nil {
			// Log but don't return — the subsequent OpenFile will fail with
			// a more specific error if the directory truly can't be created.
			log.Printf("[context-archive] MkdirAll failed for %s: %v", dir[:lastSlash], mkErr)
		}
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	a.items = append(a.items, item)
	if len(a.items) > maxInMemoryItems {
		a.items = a.items[len(a.items)-maxInMemoryItems:]
	}
	a.rebuildNodeIndexLocked() // audit 2026-11-25: maintain NodeID→index for O(1) lookups
	a.indexDirty = true

	f, err := os.OpenFile(a.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(append(data, '\n'))
	if err == nil {
		if stat, statErr := f.Stat(); statErr == nil {
			a.lastOffset = stat.Size()
		}
	}
	return err
}

// GetByNodeIDs returns items matching the given node IDs.
// Used by FoldEngine.Decompress to recover folded content from the archive.
// Returns items in the order they are found in the archive.
func (a *ContextArchive) GetByNodeIDs(nodeIDs []string) []MemoryItem {
	a.mu.RLock()
	defer a.mu.RUnlock()

	if len(nodeIDs) == 0 {
		return nil
	}
	// Use nodeIndex for O(1) lookup per ID (audit 2026-11-25: was O(n×m)).
	var result []MemoryItem
	for _, id := range nodeIDs {
		if idx, ok := a.nodeIndex[id]; ok {
			result = append(result, a.items[idx])
		}
	}
	return result
}

func (a *ContextArchive) Load() error {
	a.mu.Lock()
	defer a.mu.Unlock()

	info, err := os.Stat(a.path)
	if err != nil {
		if os.IsNotExist(err) {
			a.lastOffset = 0
			a.items = nil
			return nil
		}
		return err
	}

	// If file was truncated or replaced, reset offset
	if info.Size() < a.lastOffset {
		a.lastOffset = 0
		a.items = nil
		a.rebuildNodeIndexLocked()
	}

	if info.Size() == a.lastOffset {
		return nil // No new data
	}

	f, err := os.Open(a.path)
	if err != nil {
		return err
	}
	defer f.Close()

	if _, err := f.Seek(a.lastOffset, 0); err != nil {
		return err
	}

	// Read new lines
	decoder := json.NewDecoder(f)
	newCount := 0
	for decoder.More() {
		var item MemoryItem
		if err := decoder.Decode(&item); err != nil {
			break // skip malformed line
		}
		a.items = append(a.items, item)
		newCount++
	}

	// Enforce in-memory limit
	if len(a.items) > maxInMemoryItems {
		a.items = a.items[len(a.items)-maxInMemoryItems:]
	}

	if newCount > 0 {
		a.indexDirty = true
	}
	a.rebuildNodeIndexLocked()     // audit 2026-11-25: rebuild after load
	a.lastOffset, _ = f.Seek(0, 1) // current position

	return nil
}

// BuildIndex lazily constructs the BM25 corpus if dirty.
func (a *ContextArchive) BuildIndex() {
	a.mu.RLock()
	if !a.indexDirty && a.index != nil {
		a.mu.RUnlock()
		return
	}
	items := make([]MemoryItem, len(a.items))
	copy(items, a.items)
	a.mu.RUnlock()

	a.indexMu.Lock()
	defer a.indexMu.Unlock()

	docs := make(map[string]string)
	for _, item := range items {
		// M-7 (2026-10-04): Use strings.Join instead of repeated += allocation.
		parts := make([]string, 0, 3+len(item.SourceKeys))
		parts = append(parts, item.Intent, item.Goal, item.Summary)
		parts = append(parts, item.SourceKeys...)
		docs[item.NodeID] = strings.Join(parts, " ")
	}
	a.index = search.NewBM25Corpus(1.2, 0.75, docs)

	a.mu.Lock()
	a.indexDirty = false
	a.mu.Unlock()
}

// filterItemsByScope returns items matching the given taskID and projectID,
// plus any items with team/global scope (cross-task shared knowledge).
//
// Scope rules (memory tiering, Project Space & Memory Tiering design Phase 3):
//   - ScopeTeam / ScopeGlobal → always included (cross-task sharing)
//   - ScopeProject → included if ProjectID == projectScope (cross-task sharing
//     within the same project space)
//   - ScopeTask / empty (legacy) → only if TaskID == taskScope
//
// GUARD (P3.2, 2026-10-22): task_scope is TASK-level isolation, NOT tenant
// isolation. It answers "which task may recall this memory", never "which
// tenant owns this data" — the codebase has no tenant_id anywhere (verified:
// 0 occurrences; store/ is one process-level SQLite; engine graphs are keyed
// by task only). Do NOT treat this filter as evidence of multi-tenancy. The
// SaaS boundary (per-tenant process isolation + gateway routing) is designed
// in docs/architecture/SAAS_BOUNDARY_DESIGN.md and deliberately NOT built.
func filterItemsByScope(items []MemoryItem, taskScope, projectScope string) []MemoryItem {
	out := make([]MemoryItem, 0, len(items))
	for _, it := range items {
		// Team and global scope items are shared across all tasks.
		if it.Scope == ScopeTeam || it.Scope == ScopeGlobal {
			out = append(out, it)
			continue
		}
		// Project scope items are shared across tasks in the same project.
		if it.Scope == ScopeProject && projectScope != "" && it.ProjectID == projectScope {
			out = append(out, it)
			continue
		}
		// Task and legacy (empty) scope items are filtered by TaskID.
		if it.TaskID == taskScope {
			out = append(out, it)
		}
	}
	return out
}

// Sanitize redacts sensitive fields if the item doesn't belong to currentTaskID.
func (it *MemoryItem) Sanitize(currentTaskID string) {
	if it.TaskID != currentTaskID {
		// Clear raw data pointers for other tasks (Experience-only mode)
		it.SourceKeys = nil
		it.StepIDs = nil
		it.Checksum = "[HIDDEN]"
		// Summary can remain as it's typically semantic, but we ensure it's scrubbed
		it.Summary = redact.ScrubSecrets(it.Summary)
		it.Intent = redact.ScrubSecrets(it.Intent)
		it.Goal = redact.ScrubSecrets(it.Goal)
	}
}

// Search runs RRF hybrid search against the archive.
func (a *ContextArchive) Search(query string, embedClient EmbeddingClient, k int, taskScope, projectScope, currentTaskID string) []MemoryItem {
	return a.SearchWithOptions(query, embedClient, k, taskScope, projectScope, currentTaskID, QueryOptions{})
}

// SearchWithOptions extends Search with temporal filtering (QueryOptions).
func (a *ContextArchive) SearchWithOptions(query string, embedClient EmbeddingClient, k int, taskScope, projectScope, currentTaskID string, opts QueryOptions) []MemoryItem {
	// Ensure loaded and indexed (Optimized Lazy Path)
	a.Load()
	a.BuildIndex()

	a.mu.RLock()
	items := make([]MemoryItem, len(a.items))
	copy(items, a.items)
	a.mu.RUnlock()

	// Pre-filter by task+project scope BEFORE ranking
	if taskScope != "" {
		items = filterItemsByScope(items, taskScope, projectScope)
	}

	// Pre-filter by temporal window BEFORE ranking
	items = filterByTimeRange(items, opts)

	// Pre-filter by status: skip superseded/stale items (self-healing §1).
	items = filterActiveItems(items)

	a.indexMu.RLock()
	bm25Rank := map[string]float64{}
	if a.index != nil {
		bm25Rank = a.index.Score(query)
	}
	a.indexMu.RUnlock()

	// Dense rank from cached embeddings — over the (already filtered) item set
	embeds := make(map[string][]float32)
	itemMap := make(map[string]MemoryItem)
	for _, item := range items {
		itemMap[item.NodeID] = item
		if len(item.Embedding) > 0 {
			embeds[item.NodeID] = item.Embedding
		}
	}

	denseRank := map[string]float64{}
	if embedClient != nil && len(embeds) > 0 {
		// audit 2026-11-25: derive from lifecycleCtx so embedding is
		// cancellable on shutdown, instead of context.Background().
		a.mu.RLock()
		lifecycleCtx := a.lifecycleCtx
		a.mu.RUnlock()
		embedCtx, embedCancel := context.WithTimeout(lifecycleCtx, 10*time.Second)
		qVec, err := embedClient.Embed(embedCtx, query)
		embedCancel()
		if err != nil {
			log.Printf("[context-archive] embedding query failed, degrading to BM25-only: %v", err)
		} else {
			denseRank = search.CosineRank(qVec, embeds)
		}
	}

	merged := search.RRFMergeCapped(defaultRRFMaxPerSource, bm25Rank, denseRank)

	type scoredItem struct {
		id    string
		score float64
	}
	// Apply temporal decay weight (memory tiering gap C, 2026-10-23):
	// recent memories rank above stale ones at equal semantic relevance.
	now := time.Now()
	var sorted []scoredItem
	for id, score := range merged {
		weight := 1.0
		if item, ok := itemMap[id]; ok {
			weight = computeDecayWeight(item.Timestamp, now)
		}
		sorted = append(sorted, scoredItem{id, score * weight})
	}
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].score > sorted[j].score })

	results := make([]MemoryItem, 0, k)
	for i := 0; i < k && i < len(sorted); i++ {
		if item, ok := itemMap[sorted[i].id]; ok {
			// Apply Privacy Sanitize (ADDED 2026-09-01)
			item.Sanitize(currentTaskID)
			results = append(results, item)
		}
	}
	return results
}

// --- Prune (TTL cleanup) ---

// PruneExpired removes items past their TTL and rewrites the archive file.
// Items with TTL == nil are never expired, and pinned items are skipped even when
// they do carry one (a constraint must outlive the retention window that applies to
// ordinary turns). Returns number of items pruned and any error.
func (a *ContextArchive) PruneExpired(now time.Time) (pruned int, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if len(a.items) == 0 {
		return 0, nil
	}

	keep := make([]MemoryItem, 0, len(a.items))
	for _, item := range a.items {
		if item.Pinned || item.TTL == nil || now.Before(*item.TTL) {
			keep = append(keep, item)
		}
	}

	pruned = len(a.items) - len(keep)
	if pruned == 0 {
		return 0, nil
	}

	a.items = keep
	a.rebuildNodeIndexLocked() // audit 2026-11-25: rebuild after prune
	if err := a.writeFileLocked(); err != nil {
		return pruned, err
	}
	a.ttlPruned += pruned
	a.indexDirty = true
	return pruned, nil
}

// ArchiveScope specifies which archive entries to delete.
// At least one field must be non-empty. Empty fields are treated as
// "no filter on this dimension".
//
// See docs/completed/2026-10-21/SESSION_MEMORY_DELETION_DESIGN.md.
type ArchiveScope struct {
	TaskID string // if non-empty, delete entries with this TaskID
}

// matchesScope returns true if the item matches at least one non-empty
// scope field (i.e. should be deleted).
func (s ArchiveScope) matchesScope(item MemoryItem) bool {
	if s.TaskID != "" && item.TaskID == s.TaskID {
		return true
	}
	return false
}

// DeleteByScope removes archive entries matching the scope filter, rewrites
// the .jsonl file, and marks the BM25 index for rebuild.
// Returns the count of items deleted.
//
// ContextArchive is JSONL-based (not SQLite), so deletion is implemented as
// filter-in-memory + rewrite-file — the same pattern as PruneExpired.
// See docs/completed/2026-10-21/SESSION_MEMORY_DELETION_DESIGN.md §Storage Layer Changes.
func (a *ContextArchive) DeleteByScope(scope ArchiveScope) (deleted int, err error) {
	if scope.TaskID == "" {
		return 0, fmt.Errorf("DeleteByScope: at least one scope field must be non-empty")
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	if len(a.items) == 0 {
		return 0, nil
	}

	keep := make([]MemoryItem, 0, len(a.items))
	for _, item := range a.items {
		if scope.matchesScope(item) {
			deleted++
			continue
		}
		keep = append(keep, item)
	}

	if deleted == 0 {
		return 0, nil
	}

	a.items = keep
	a.rebuildNodeIndexLocked() // audit 2026-11-25: rebuild after delete
	if err := a.writeFileLocked(); err != nil {
		return deleted, err
	}
	a.indexDirty = true
	return deleted, nil
}

// PinnedFor returns the pinned items in one task scope, oldest first.
//
// Used by the chat turn builder to render standing constraints before the model
// plans: a constraint that is only findable by semantic similarity is exactly the
// thing that fails to surface when the agent is about to run the command it forbids.
func (a *ContextArchive) PinnedFor(taskID string) []MemoryItem {
	a.mu.RLock()
	defer a.mu.RUnlock()
	var out []MemoryItem
	for _, item := range a.items {
		if item.Pinned && item.TaskID == taskID && item.Status != "superseded" && item.Status != "stale" {
			out = append(out, item)
		}
	}
	return out
}

// SupersedePinned marks older constraints on the same predicate as superseded.
//
// Two constraints on the same predicate that both render are worse than one: the
// model sees "always use the wrapper" and "raw is fine here" and picks whichever it
// read last. Newest wins, and the older item stays in the archive as a superseded
// record rather than being deleted — the history of a rule change is worth keeping.
//
// Scoped to taskID so one conversation's instruction cannot retire another's.
// Returns how many items were superseded.
func (a *ContextArchive) SupersedePinned(taskID, appliesTo, newNodeID string) (int, error) {
	if taskID == "" || appliesTo == "" || newNodeID == "" {
		return 0, nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()

	changed := 0
	for i := range a.items {
		it := &a.items[i]
		if !it.Pinned || it.TaskID != taskID || it.AppliesTo != appliesTo || it.NodeID == newNodeID {
			continue
		}
		if it.Status == "superseded" {
			continue
		}
		it.Status = "superseded"
		it.SupersededBy = newNodeID
		changed++
	}
	if changed == 0 {
		return 0, nil
	}
	// Node contents changed, not the shape of the index, but the file must be
	// rewritten: a restart re-reads it and would otherwise resurrect the old rule.
	if err := a.writeFileLocked(); err != nil {
		return changed, err
	}
	a.indexDirty = true
	return changed, nil
}

// writeFileLocked rewrites the .jsonl file from a.items and updates lastOffset.
// Caller MUST hold a.mu.
func (a *ContextArchive) writeFileLocked() error {
	var buf strings.Builder
	for _, item := range a.items {
		data, err := json.Marshal(item)
		if err != nil {
			return err
		}
		buf.Write(data)
		buf.WriteByte('\n')
	}
	content := []byte(buf.String())
	err := os.WriteFile(a.path, content, 0644)
	if err == nil {
		a.lastOffset = int64(len(content))
	}
	return err
}

// MarkStaleByStep marks all MemoryItems matching the given taskID and any of
// stepIDs as "stale" (self-healing §3: CycleBreaker stale memory patch hook).
// Called when the CycleBreaker reaches its fuse limit — the failing step's
// contributing memory is presumed unreliable and should not be recalled in
// future searches. Returns the count of items marked stale.
func (a *ContextArchive) MarkStaleByStep(taskID string, stepIDs []string) int {
	if taskID == "" || len(stepIDs) == 0 {
		return 0
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	stepSet := make(map[string]bool, len(stepIDs))
	for _, sid := range stepIDs {
		stepSet[sid] = true
	}

	marked := 0
	for i := range a.items {
		if a.items[i].TaskID != taskID {
			continue
		}
		for _, sid := range a.items[i].StepIDs {
			if stepSet[sid] && a.items[i].Status != "stale" {
				a.items[i].Status = "stale"
				marked++
				break
			}
		}
	}

	if marked > 0 {
		// audit fix L1: surface writeFileLocked failure — previously swallowed,
		// so stale markers were set in memory but lost on restart.
		if werr := a.writeFileLocked(); werr != nil {
			fmt.Fprintf(os.Stderr, "[context-archive] WARN: failed to persist stale markers: %v\n", werr)
		}
		a.indexDirty = true
	}
	return marked
}

// --- Forest Search (Kruskal sink core layer) ---

// ForestResult bundles the selected MemoryItems with the edges of the Kruskal forest.
type ForestResult struct {
	Nodes []MemoryItem   `json:"nodes"`
	Edges []WeightedEdge `json:"edges"`
}

// SearchForest runs RRF hybrid search then optimizes the top-L seeds into
// a non-redundant forest via BuildSemanticEdges + MaxWeightForest.
// When no embeddings are available, degrades to RRF-only (returns empty forest edges).
func (a *ContextArchive) SearchForest(
	query string,
	embedClient EmbeddingClient,
	k int,
	redundancyThreshold float64,
	taskScope, projectScope, currentTaskID string,
) (ForestResult, error) {
	return a.SearchForestWithOptions(query, embedClient, k, redundancyThreshold, taskScope, projectScope, currentTaskID, QueryOptions{})
}

// SearchForestWithOptions extends SearchForest with temporal filtering.
func (a *ContextArchive) SearchForestWithOptions(
	query string,
	embedClient EmbeddingClient,
	k int,
	redundancyThreshold float64,
	taskScope, projectScope, currentTaskID string,
	opts QueryOptions,
) (ForestResult, error) {
	if len(query) == 0 {
		return ForestResult{}, nil
	}

	rrf := a.SearchWithOptions(query, embedClient, k*3, taskScope, projectScope, currentTaskID, opts) // top-L seeds (L ≈ 3K)
	if len(rrf) == 0 {
		return ForestResult{}, nil
	}

	// Expand with 1-hop neighbors from fact-level graph edges (causal/entity).
	rrf = a.expandWithLinkedItems(rrf)

	seedIDs := make([]string, 0, len(rrf))
	embeddings := make(map[string][]float32)
	itemMap := make(map[string]MemoryItem)

	for _, item := range rrf {
		seedIDs = append(seedIDs, item.NodeID)
		itemMap[item.NodeID] = item
		if len(item.Embedding) > 0 {
			embeddings[item.NodeID] = item.Embedding
		}
	}

	schemaEdges := make([]WeightedEdge, 0)
	for _, item := range rrf {
		if item.ParentID != "" {
			schemaEdges = append(schemaEdges, WeightedEdge{
				From:     item.ParentID,
				To:       item.NodeID,
				Weight:   1.0,
				EdgeType: "schema",
			})
		}
	}

	semanticEdges := BuildSemanticEdges(embeddings, 8)
	selectedIDs, forestEdges := MaxWeightForest(seedIDs, schemaEdges, semanticEdges, redundancyThreshold, k)

	selected := make([]MemoryItem, 0, len(selectedIDs))
	for _, id := range selectedIDs {
		if item, ok := itemMap[id]; ok {
			selected = append(selected, item)
		}
	}

	return ForestResult{
		Nodes: selected,
		Edges: forestEdges,
	}, nil
}

// ─── ArchiveQuery Methods (P0-3, ADDED 2026-10-10) ────────────────────────
//
// See docs/completed/CONTEXT_ARCHIVE_TOPIC_SEGMENTATION_DESIGN.md §4.
// Three query methods at different granularities for the four consumption
// paths (B: Planner Role, C: Step Plan Mode, D: Regular Step Warm layer).

// SearchRecentStepSummaries returns the most recent N step summaries for
// the given task. Used by Path C (Step Plan Mode) — only needs upstream
// dependencies, not full search.
//
// Items are sorted by Timestamp descending (most recent first) and limited
// to N. Only items with non-empty Summary are returned.
//
// projectScope enables ScopeProject cross-task recall within the same project
// space (Phase 3). Pass "" to disable project-level sharing (legacy behavior).
func (a *ContextArchive) SearchRecentStepSummaries(taskID, projectScope string, n int) []MemoryItem {
	if a == nil || taskID == "" || n <= 0 {
		return nil
	}
	a.Load()

	a.mu.RLock()
	items := make([]MemoryItem, len(a.items))
	copy(items, a.items)
	a.mu.RUnlock()

	items = filterItemsByScope(items, taskID, projectScope)

	// Filter to only items with summaries.
	filtered := make([]MemoryItem, 0, len(items))
	for _, it := range items {
		if it.Summary != "" {
			filtered = append(filtered, it)
		}
	}

	// Sort by timestamp descending (most recent first).
	sort.Slice(filtered, func(i, j int) bool {
		return filtered[i].Timestamp.After(filtered[j].Timestamp)
	})

	if len(filtered) > n {
		filtered = filtered[:n]
	}
	return filtered
}

// SearchAllStepSummaries returns all step summaries for the given task,
// ranked by BM25 relevance to the query. Used by Path B (Planner Role) —
// needs full task history for DAG planning.
//
// projectScope enables ScopeProject cross-task recall (Phase 3).
func (a *ContextArchive) SearchAllStepSummaries(taskID, projectScope, query string, n int) []MemoryItem {
	if a == nil || taskID == "" || n <= 0 {
		return nil
	}
	// Delegate to existing Search with task+project scope.
	return a.Search(query, nil, n, taskID, projectScope, taskID)
}

// SearchSegments returns sealed segment summaries for the given task scope.
// Used by Path D (Regular Step Warm layer) — provides segment-level overview
// without full text, reducing token cost.
//
// This is a lightweight wrapper that filters the archive by task scope and
// returns items with their Summary field as the segment representation.
// A full SegmentManager integration (Path A) would provide richer segment
// structures; this method provides the archive-based fallback.
//
// projectScope enables ScopeProject cross-task recall (Phase 3).
func (a *ContextArchive) SearchSegments(taskScope, projectScope string, n int) []MemoryItem {
	if a == nil || taskScope == "" || n <= 0 {
		return nil
	}
	a.Load()

	a.mu.RLock()
	items := make([]MemoryItem, len(a.items))
	copy(items, a.items)
	a.mu.RUnlock()

	items = filterItemsByScope(items, taskScope, projectScope)

	// Sort by timestamp descending.
	sort.Slice(items, func(i, j int) bool {
		return items[i].Timestamp.After(items[j].Timestamp)
	})

	if len(items) > n {
		items = items[:n]
	}
	return items
}
