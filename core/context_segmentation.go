package core

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ---------------------------------------------------------------------------
// Topic Segmentation (Chat Memory)
// ---------------------------------------------------------------------------

const (
	segmentStayThreshold   = 0.20 // Jaccard threshold for STAY
	segmentSealThreshold   = 0.05 // Jaccard threshold below which to SEAL
	segmentMaxItems        = 50   // max items per segment before forced seal
	segmentSummaryMaxChars = 200  // fallback summary max chars
	// segmentItemTextMaxChars bounds what one item contributes to the summarizer
	// input. A turn is usually far shorter; this exists so one pasted file cannot
	// make a segment hold megabytes.
	segmentItemTextMaxChars = 400
)

// MemorySegment is a sealed topic segment containing multiple MemoryItems.
type MemorySegment struct {
	SegmentID  string    `json:"segment_id"`
	SourceType string    `json:"source_type"` // "chat"
	TaskScope  string    `json:"task_scope"`
	TopicTitle string    `json:"topic_title"`
	Summary    string    `json:"summary"`
	ItemIDs    []string  `json:"item_ids"`
	ItemCount  int       `json:"item_count"`
	StartTime  time.Time `json:"start_time"`
	EndTime    time.Time `json:"end_time"`
	IsSealed   bool      `json:"is_sealed"`
	embedding  []float32

	// itemTexts holds the (truncated) text of each item, so a summarizer has
	// something to summarize. Deliberately unexported and therefore not persisted:
	// it is the input to the summary, and the summary is what belongs on disk.
	// Bounded by segmentMaxItems × segmentItemTextMaxChars per segment, at most one
	// live segment per scope plus MaxSealed sealed ones.
	itemTexts []string

	// summaryFinal records whether Summary came from the summarizer (or the
	// no-texts fallback) rather than the cheap title→lastID placeholder. A reader
	// that needs a real summary can skip segments where it is false.
	summaryFinal bool
}

// SegmentManager manages topic segments for chat memory.
// It is thread-safe and persists sealed segments to a JSONL file.
type SegmentManager struct {
	mu             sync.RWMutex
	active         map[string]*MemorySegment // taskScope -> active segment
	sealedPath     string
	sealed         []MemorySegment
	sealedTotal    int // absolute count of segments ever sealed for this manager
	segmentLinks   map[string][]string
	summarizer     func(*MemorySegment) string
	embedClient    EmbeddingClient
	segmentCounter atomic.Int64

	// MaxSealed bounds how many sealed segments are retained in memory. 0 means
	// unbounded, which is what the task-side FoldEngine needs: it keeps a
	// FoldBaseline index into this list and stops folding when the count stops
	// growing, so evicting under it would freeze that path permanently.
	//
	// The chat path sets it, because there the manager is process-wide and serves
	// every session for the life of the process: without a cap, wiring segmentation
	// into chat would add a monotonically growing list, one entry per topic change
	// ever seen. Eviction is from the front (oldest first) and does not renumber
	// anything — sealedTotal stays absolute, so GetSealedSince keeps its contract.
	MaxSealed int
}

func NewSegmentManager(sealedPath string) *SegmentManager {
	return &SegmentManager{
		active:     make(map[string]*MemorySegment),
		sealedPath: sealedPath,
	}
}

// AddItem processes a new MemoryItem and decides whether to keep it in the
// current segment or seal the current segment and start a new one.
func (m *SegmentManager) AddItem(item MemoryItem, taskScope string) *MemorySegment {
	m.mu.Lock()
	defer m.mu.Unlock()

	active := m.active[taskScope]
	if active == nil {
		active = m.openSegmentLocked(taskScope, item)
		m.active[taskScope] = active
		return active
	}

	sim := jaccardSimilarity(
		strings.ToLower(item.Intent)+" "+strings.ToLower(item.Summary),
		strings.ToLower(active.TopicTitle)+" "+strings.ToLower(active.Summary),
	)
	if len(item.Embedding) > 0 && len(active.embedding) > 0 {
		sim = cosineSimilarity(item.Embedding, active.embedding)
	}

	if len(active.ItemIDs) >= segmentMaxItems {
		m.sealSegmentLocked(active)
		active = m.openSegmentLocked(taskScope, item)
		m.active[taskScope] = active
		return active
	}

	if sim < segmentSealThreshold {
		m.sealSegmentLocked(active)
		active = m.openSegmentLocked(taskScope, item)
		m.active[taskScope] = active
		return active
	}

	// STAY
	active.ItemIDs = append(active.ItemIDs, item.NodeID)
	active.ItemCount++
	active.EndTime = item.Timestamp
	active.itemTexts = append(active.itemTexts, segmentItemText(item))
	return active
}

// segmentItemText is what a summarizer sees for one item: the user's ask and the
// answer, truncated. Both halves matter — the ask alone loses the outcome, which is
// what a later turn usually needs.
func segmentItemText(item MemoryItem) string {
	text := item.Intent
	if item.Summary != "" {
		if text != "" {
			text += "\n→ "
		}
		text += item.Summary
	}
	return truncateStr(text, segmentItemTextMaxChars)
}

// Texts returns a copy of the per-item texts this segment was built from.
//
// A copy because the summarizer runs on a snapshot: handing out the live slice would
// let a caller (or a future concurrent summarizer) race the STAY append in AddItem.
func (s *MemorySegment) Texts() []string {
	if s == nil || len(s.itemTexts) == 0 {
		return nil
	}
	out := make([]string, len(s.itemTexts))
	copy(out, s.itemTexts)
	return out
}

// SummaryIsFinal reports whether Summary was produced from the segment's text
// (summarizer or fallback), rather than being the title→lastID placeholder.
func (s *MemorySegment) SummaryIsFinal() bool {
	return s != nil && s.summaryFinal
}

// SealActive seals the active segment for the given taskScope.
func (m *SegmentManager) SealActive(taskScope string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if seg, ok := m.active[taskScope]; ok {
		m.sealSegmentLocked(seg)
		delete(m.active, taskScope)
	}
}

// SealedCount returns how many segments have been sealed in total, including any
// already evicted from memory by MaxSealed. It is absolute on purpose: callers
// (FoldEngine's FoldBaseline) hold a value from an earlier call and compare it
// against this one to learn "did anything new seal".
func (m *SegmentManager) SealedCount() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.sealedTotal
}

// GetSealedSince returns sealed segments from index n onwards.
// Used by FoldEngine to get new sealed segments since the last fold baseline.
// Returns nil if n >= the total sealed count.
//
// Indices are absolute (see sealedTotal). A baseline that predates eviction — only
// possible when MaxSealed is set, which the task side does not do — yields the whole
// retained window rather than silently nothing, so a caller can still fold.
func (m *SegmentManager) GetSealedSince(n int) []MemorySegment {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if n < 0 || n >= m.sealedTotal {
		return nil
	}
	offset := m.sealedTotal - len(m.sealed)
	if n < offset {
		n = offset
	}
	start := n - offset
	result := make([]MemorySegment, len(m.sealed)-start)
	copy(result, m.sealed[start:])
	return result
}

// SealedForScope returns the sealed segments of one taskScope, oldest first.
//
// This is what a shared manager must be asked when folding (G7): the task-side manager
// serves every task in the process, and GetSealedSince counts manager-wide, so asking
// "what sealed since my baseline" would hand task B the segments task A produced.
func (m *SegmentManager) SealedForScope(taskScope string) []MemorySegment {
	if m == nil || taskScope == "" {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []MemorySegment
	for i := range m.sealed {
		if m.sealed[i].TaskScope == taskScope {
			out = append(out, m.sealed[i])
		}
	}
	return out
}

// DiscardScope drops every segment of one taskScope — the active one and its sealed
// entries — after the task has terminated.
//
// Only the task-side manager uses this (see DirectedEngine.clearTaskFold): fold state for
// a finished task is useless, and without dropping, the shared sealed list would grow
// with every task ever run. sealedTotal stays monotonic; on a manager that discards,
// GetSealedSince indices are no longer meaningful and nothing on the task side uses them
// (FoldEngine keys folded work by segment ID per scope).
func (m *SegmentManager) DiscardScope(taskScope string) {
	if m == nil || taskScope == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.active, taskScope)
	if len(m.sealed) == 0 {
		return
	}
	kept := make([]MemorySegment, 0, len(m.sealed))
	for _, seg := range m.sealed {
		if seg.TaskScope != taskScope {
			kept = append(kept, seg)
		}
	}
	m.sealed = kept
}

// SealedSummariesFor returns the cached summaries of one scope's sealed segments,
// oldest first, plus how many items they cover.
//
// This is what makes a summary reusable: a segment seals once, its summary is
// computed once, and every later request reads the same bytes. That stability is the
// point — a summary recomputed from a growing history changes shape every turn, and a
// changed prefix is a cold prompt cache.
//
// covered is what lets a caller align the two scales: one item is added per turn
// (indexTurn), so covered is "the number of turns these summaries already account
// for". If an item was ever lost (a failed indexTurn), the alignment drifts by one
// turn — a turn summarised twice or left raw, not a correctness break.
func (m *SegmentManager) SealedSummariesFor(taskScope string) (summaries []string, covered int) {
	if m == nil || taskScope == "" {
		return nil, 0
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for i := range m.sealed {
		if m.sealed[i].TaskScope != taskScope {
			continue
		}
		summaries = append(summaries, m.sealed[i].Summary)
		covered += m.sealed[i].ItemCount
	}
	return summaries, covered
}

// Forget drops the manager's working state for one scope, leaving sealed history
// intact.
//
// The active segment is the in-memory working set for a conversation that is being
// cleared: keeping it would let a deleted conversation keep accreting into the same
// topic after the user asked for a clean slate. Sealed segments are history — they
// are what recall reads — and they are bounded by MaxSealed instead of deleted,
// because removing one would renumber every index after it.
func (m *SegmentManager) Forget(taskScope string) {
	if m == nil || taskScope == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.active, taskScope)
}

// ActiveSegment returns the current active segment for a taskScope, or nil.
func (m *SegmentManager) ActiveSegment(taskScope string) *MemorySegment {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.active[taskScope]
}

func (m *SegmentManager) openSegmentLocked(taskScope string, first MemoryItem) *MemorySegment {
	title := truncateStr(first.Intent, segmentSummaryMaxChars)
	if title == "" {
		title = truncateStr(first.Summary, segmentSummaryMaxChars)
	}
	return &MemorySegment{
		SegmentID:  fmt.Sprintf("seg_%s_%d", taskScope, m.segmentCounter.Add(1)),
		SourceType: "chat",
		TaskScope:  taskScope,
		TopicTitle: title,
		Summary:    title,
		ItemIDs:    []string{first.NodeID},
		ItemCount:  1,
		StartTime:  first.Timestamp,
		EndTime:    first.Timestamp,
		IsSealed:   false,
		embedding:  first.Embedding,
		itemTexts:  []string{segmentItemText(first)},
	}
}

// SetSummarizer sets the summarizer used at seal time.
//
// It is called while the manager's lock is held, so it must be cheap and in-process
// — the deterministic extraction path is what this is for. An LLM call here would
// stall every other scope's AddItem for as long as the model takes; if a model-based
// summary is ever wanted, compute it outside the lock and cache it on the segment
// instead of dropping it into this hook.
func (m *SegmentManager) SetSummarizer(fn func(*MemorySegment) string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.summarizer = fn
}

// SetEmbeddingClient sets the embedding client used for cross-segment linking.
func (m *SegmentManager) SetEmbeddingClient(client EmbeddingClient) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.embedClient = client
}

func (m *SegmentManager) sealSegmentLocked(seg *MemorySegment) {
	seg.IsSealed = true
	seg.EndTime = time.Now()

	// Summary: the injected summarizer over the segment's own text, else the cheap
	// placeholder. summaryFinal says which happened, so a reader that needs real
	// content does not mistake a title for a summary.
	if m.summarizer != nil {
		seg.Summary = m.summarizer(seg)
		seg.summaryFinal = true
	} else if seg.ItemCount > 1 && len(seg.ItemIDs) > 0 {
		lastID := seg.ItemIDs[len(seg.ItemIDs)-1]
		seg.Summary = seg.TopicTitle + " \u2192 " + lastID
	}

	// Persist to JSONL
	if m.sealedPath != "" {
		data, err := json.Marshal(seg)
		if err != nil {
			return
		}
		m.appendSealedFile(data)
	}
	m.sealed = append(m.sealed, *seg)
	m.sealedTotal++
	if m.MaxSealed > 0 && len(m.sealed) > m.MaxSealed {
		// Oldest first: the newest segments are the ones a later turn is most
		// likely to still be talking about.
		drop := len(m.sealed) - m.MaxSealed
		m.sealed = append(m.sealed[:0:0], m.sealed[drop:]...)
	}
	m.linkSealedSegmentLocked(seg)
}

// linkSealedSegmentLocked creates cross-segment links.
const crossSegmentLinkThreshold = 0.75

func (m *SegmentManager) linkSealedSegmentLocked(seg *MemorySegment) {
	if m.segmentLinks == nil {
		m.segmentLinks = make(map[string][]string)
	}
	start := 0
	if len(m.sealed) > 20 {
		start = len(m.sealed) - 20
	}
	for i := start; i < len(m.sealed); i++ {
		other := &m.sealed[i]
		if other.SegmentID == seg.SegmentID {
			continue
		}
		var sim float64
		if len(seg.embedding) > 0 && len(other.embedding) > 0 {
			sim = cosineSimilarity(seg.embedding, other.embedding)
		} else {
			sim = jaccardSimilarity(
				strings.ToLower(seg.TopicTitle)+" "+strings.ToLower(seg.Summary),
				strings.ToLower(other.TopicTitle)+" "+strings.ToLower(other.Summary),
			)
		}
		if sim >= crossSegmentLinkThreshold {
			m.segmentLinks[seg.SegmentID] = append(m.segmentLinks[seg.SegmentID], other.SegmentID)
			m.segmentLinks[other.SegmentID] = append(m.segmentLinks[other.SegmentID], seg.SegmentID)
		}
	}
}

// GetSegmentLinks returns cross-segment links for a segment ID (P2-12).
func (m *SegmentManager) GetSegmentLinks(segmentID string) []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.segmentLinks[segmentID]
}

// ---------------------------------------------------------------------------
// Trace Weaver (P2-4): Cross-Segment Semantic Linking (Membox method)
// ---------------------------------------------------------------------------
//
// Trace Weaver extends the basic 1-hop segmentLinks with two capabilities:
//   1. FollowTrace — BFS through segmentLinks to find all transitively
//      connected segments, returned in temporal order (topic evolution).
//   2. WeaveTrace  — Combine segment summaries into a coherent narrative
//      string with temporal markers for context retrieval.
//
// The Membox paper method: when a topic resurfaces across multiple segments
// (e.g., user discusses "auth" in segment 1, switches to "UI" in segment 2,
// then returns to "auth" in segment 3), Trace Weaver follows the semantic
// links to reconstruct the full topic trace, providing complete context
// rather than just the most recent segment.

const traceWeaverDefaultDepth = 3 // max BFS hops for trace following

// SegmentTrace is a chain of semantically linked segments in temporal order.
type SegmentTrace struct {
	Segments []MemorySegment // ordered by StartTime ascending
	TraceID  string          // originating segment ID
}

// FollowTrace builds a trace from a starting segment by transitively
// following cross-segment links up to maxDepth hops. Returns segments
// ordered by StartTime ascending (temporal order = topic evolution).
//
// If maxDepth <= 0, uses traceWeaverDefaultDepth (3).
// If the segmentID has no links, returns a trace containing only the
// starting segment (if found in sealed segments).
func (m *SegmentManager) FollowTrace(segmentID string, maxDepth int) SegmentTrace {
	if maxDepth <= 0 {
		maxDepth = traceWeaverDefaultDepth
	}

	m.mu.RLock()
	defer m.mu.RUnlock()

	trace := SegmentTrace{TraceID: segmentID}

	// BFS through segmentLinks.
	visited := map[string]bool{segmentID: true}
	queue := []struct {
		id    string
		depth int
	}{{segmentID, 0}}

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]

		if cur.depth >= maxDepth {
			continue
		}
		for _, neighbor := range m.segmentLinks[cur.id] {
			if !visited[neighbor] {
				visited[neighbor] = true
				queue = append(queue, struct {
					id    string
					depth int
				}{neighbor, cur.depth + 1})
			}
		}
	}

	// Collect MemorySegment objects from sealed segments.
	for i := range m.sealed {
		if visited[m.sealed[i].SegmentID] {
			trace.Segments = append(trace.Segments, m.sealed[i])
		}
	}

	// Sort by StartTime ascending (temporal order).
	sort.Slice(trace.Segments, func(i, j int) bool {
		return trace.Segments[i].StartTime.Before(trace.Segments[j].StartTime)
	})

	return trace
}

// WeaveTrace combines segment summaries into a coherent narrative string.
// Each segment is formatted with a temporal marker and its summary,
// producing a single context string that shows topic evolution over time.
//
// Example output:
//
//	→ [10:00] auth design: discussed token rotation strategy
//	→ [10:15] auth design: refined refresh token lifetime to 15min
//	→ [10:30] auth design: concluded with sliding window approach
func (m *SegmentManager) WeaveTrace(trace SegmentTrace) string {
	if len(trace.Segments) == 0 {
		return ""
	}

	var b strings.Builder
	for _, seg := range trace.Segments {
		title := seg.TopicTitle
		if title == "" {
			title = seg.Summary
		}
		fmt.Fprintf(&b, "→ [%s] %s: %s\n",
			seg.StartTime.Format("15:04"),
			title,
			seg.Summary,
		)
	}
	return b.String()
}

func (m *SegmentManager) appendSealedFile(data []byte) {
	dir := strings.ReplaceAll(m.sealedPath, "\\", "/")
	lastSlash := strings.LastIndex(dir, "/")
	if lastSlash != -1 {
		os.MkdirAll(dir[:lastSlash], 0755)
	}
	f, err := os.OpenFile(m.sealedPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return
	}
	defer f.Close()
	f.Write(append(data, '\n'))
}

// ---------------------------------------------------------------------------
// Step Context Budget (Task Prompt Pruning)
// ---------------------------------------------------------------------------

const (
	defaultBudgetTokens = 6000
	minBudgetTokens     = 2000
	keepRecentSteps     = 3
	budgetTightenFactor = 0.7
	latencyBaselineSec  = 15.0
	latencyWindowSize   = 5
)

// StepContextBudget tracks the per-task context budget.
type StepContextBudget struct {
	TaskID       string    `json:"task_id"`
	BudgetTokens int       `json:"budget_tokens"`
	MinTokens    int       `json:"min_tokens"`
	KeepRecent   int       `json:"keep_recent"`
	LastAdjusted time.Time `json:"last_adjusted"`
}

// BudgetManager manages per-task context budgets with latency feedback.
type BudgetManager struct {
	mu            sync.RWMutex
	budgets       map[string]*StepContextBudget
	latencyWindow []float64
}

func NewBudgetManager() *BudgetManager {
	return &BudgetManager{
		budgets:       make(map[string]*StepContextBudget),
		latencyWindow: make([]float64, 0, latencyWindowSize),
	}
}

// CleanupBudget removes the budget entry for a completed task.
// Call this when a task terminates to prevent the budgets map from growing
// without bound (audit H10).
func (m *BudgetManager) CleanupBudget(taskID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.budgets, taskID)
}

// GetBudget returns the current token budget for a task, or the default.
func (m *BudgetManager) GetBudget(taskID string) int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if b, ok := m.budgets[taskID]; ok {
		return b.BudgetTokens
	}
	return defaultBudgetTokens
}

// RecordLatency records a step's latency and optionally tightens the budget.
func (m *BudgetManager) RecordLatency(taskID string, seconds float64) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.latencyWindow = append(m.latencyWindow, seconds)
	if len(m.latencyWindow) > latencyWindowSize {
		m.latencyWindow = m.latencyWindow[len(m.latencyWindow)-latencyWindowSize:]
	}

	avg := 0.0
	for _, s := range m.latencyWindow {
		avg += s
	}
	avg /= float64(len(m.latencyWindow))

	if avg > latencyBaselineSec {
		b, ok := m.budgets[taskID]
		if !ok {
			b = &StepContextBudget{
				TaskID: taskID, BudgetTokens: defaultBudgetTokens,
				MinTokens: minBudgetTokens, KeepRecent: keepRecentSteps,
			}
			m.budgets[taskID] = b
		}
		newBudget := int(float64(b.BudgetTokens) * budgetTightenFactor)
		if newBudget < b.MinTokens {
			newBudget = b.MinTokens
		}
		b.BudgetTokens = newBudget
		b.LastAdjusted = time.Now()
	}
}

// PruneStepContext replaces early items' summaries with micro-summaries.
func PruneStepContext(items []MemoryItem, budgetTokens, keepRecent int) ([]MemoryItem, int, int) {
	if len(items) <= keepRecent {
		total := 0
		for _, it := range items {
			total += estimateTokens(it.Summary)
		}
		return items, total, total
	}

	result := make([]MemoryItem, 0, len(items))
	earlyEnd := len(items) - keepRecent
	for _, it := range items[:earlyEnd] {
		pruned := it
		pruned.Summary = microSummary(it.Summary, 100)
		result = append(result, pruned)
	}
	result = append(result, items[earlyEnd:]...)

	origTokens := 0
	for _, it := range items {
		origTokens += estimateTokens(it.Summary)
	}
	compTokens := 0
	for _, it := range result {
		compTokens += estimateTokens(it.Summary)
	}
	return result, origTokens, compTokens
}

// ---------------------------------------------------------------------------
// Helper Functions
// ---------------------------------------------------------------------------

func jaccardSimilarity(a, b string) float64 {
	wordsA := toWordSet(strings.Fields(strings.ToLower(a)))
	wordsB := toWordSet(strings.Fields(strings.ToLower(b)))
	if len(wordsA) == 0 || len(wordsB) == 0 {
		return 0
	}
	intersection := 0
	for w := range wordsA {
		if wordsB[w] {
			intersection++
		}
	}
	union := len(wordsA) + len(wordsB) - intersection
	if union == 0 {
		return 0
	}
	return float64(intersection) / float64(union)
}

func toWordSet(words []string) map[string]bool {
	s := make(map[string]bool, len(words))
	for _, w := range words {
		s[w] = true
	}
	return s
}

func microSummary(s string, maxChars int) string {
	if len(s) <= maxChars {
		return s
	}
	half := maxChars / 2
	return s[:half] + " ... " + s[len(s)-half:]
}

func estimateTokens(s string) int {
	if len(s) == 0 {
		return 0
	}
	return (len(s) + 3) / 4
}

func truncateStr(s string, maxChars int) string {
	if len(s) <= maxChars {
		return s
	}
	return s[:maxChars]
}
