package store

import (
	"context"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Experience graph production (O61). Retrieval (fmc_retrieval.go), both storage
// backends and the single consumer (core/active_context.go) were always live;
// only the writer was missing, so no ExperienceNode has ever been produced at
// runtime. Design: docs/completed/EXPERIENCE_NODE_RUNTIME_RECORDING.md
//
// Why this is a separate entry point rather than another step inside
// RecordTaskCompletion: RecordTaskCompletion's input has already been filtered
// down to OK/Skipped steps by core/reflection.go. Every aggregate inside it
// (TaskPattern / RoleProfile / skill affinity / state potential / co-occurrence)
// is computed from that filtered set, so admitting failure steps there would
// move statistics that existing readers and existing tests depend on. Writing
// the graph from the unfiltered set on its own channel keeps all of those
// aggregates bit-for-bit identical while still producing the failure nodes
// RunFMCBatch scans for and the retried_after_failure edges that only exist
// between attempts.

const (
	// defaultExperienceGraphBudget is used when System.ExperienceGraphBudget is
	// unset or non-positive. This is also the wire point for the O2 gate: the
	// setting was declared in config/types.go and never read, and its stated
	// activation condition ("wire when experience system expands") is what this
	// producer fulfils.
	defaultExperienceGraphBudget = 5000
	// graphActionMaxRunes caps ExperienceNode.Action. Action is a human-facing
	// digest of the tool sequence; the full trace is deliberately not copied
	// into the graph — SourceText already carries the semantic retrieval text,
	// and long traces would bloat every persisted node.
	graphActionMaxRunes = 200
)

// nodeOutcome maps a StepRecord status onto the three outcomes the graph
// understands. ok=false means "not a terminal outcome we record a node for"
// (running/skipped/deprecated/unknown), so no node is produced.
func nodeOutcome(status string) (string, bool) {
	switch status {
	case "ok":
		return "success", true
	case "failed":
		return "failure", true
	case "partial", "blocked":
		return "blocked", true
	}
	return "", false
}

// graphNodeID is deterministic so replaying the same task replaces nodes in
// place instead of duplicating them, while a retry keeps its predecessor
// addressable for a retried_after_failure edge.
func graphNodeID(taskID, stepID string, stepIndex, retry int) string {
	var b strings.Builder
	b.WriteString("exp_")
	b.WriteString(taskID)
	b.WriteString("_")
	if stepID != "" {
		b.WriteString(stepID)
	} else {
		// Steps without an ID would otherwise all collapse onto one key and
		// overwrite each other inside the same task.
		b.WriteString("s")
		b.WriteString(strconv.Itoa(stepIndex))
	}
	b.WriteString("_r")
	b.WriteString(strconv.Itoa(retry))
	return b.String()
}

// summarizeToolSequence renders a trace as "a → b → c", truncated to
// graphActionMaxRunes runes. Empty when the trace carries no tool names.
func summarizeToolSequence(trace []ToolInteraction) string {
	if len(trace) == 0 {
		return ""
	}
	names := make([]string, 0, len(trace))
	for _, t := range trace {
		if t.ToolName == "" {
			continue
		}
		names = append(names, t.ToolName)
	}
	if len(names) == 0 {
		return ""
	}
	out := strings.Join(names, " → ")
	if r := []rune(out); len(r) > graphActionMaxRunes {
		out = string(r[:graphActionMaxRunes]) + "…"
	}
	return out
}

// graphDraft keeps a node together with the record index it was built from, so
// the retry edge can reconstruct the predecessor's ID even for the steps that
// fall back to an index-based ID.
type graphDraft struct {
	node  *ExperienceNode
	idx   int
	retry int
}

// RecordExperienceGraph writes ExperienceNode/ExperienceEdge rows for every
// terminal step in records, including failures. It is fail-soft by contract:
// callers treat a returned error as a log line, never as a reason to fail the
// task-completion path.
//
// Persistence is free: PersistAll's snapshot already copies es.Nodes and
// es.Edges into the single SaveExperienceBatch transaction.
func (es *ExperienceStore) RecordExperienceGraph(ctx context.Context, taskID string, records []StepRecord) error {
	if taskID == "" || len(records) == 0 {
		return nil
	}

	// Read the embedder and the budget under the read lock (SetEmbeddingClient
	// takes the write lock), then release it: an embedding call is a remote
	// round-trip and must never run while es.Mu is held.
	es.Mu.RLock()
	embedCli := es.embeddingClient
	budget := defaultExperienceGraphBudget
	if es.System != nil && es.System.ExperienceGraphBudget > 0 {
		budget = es.System.ExperienceGraphBudget
	}
	es.Mu.RUnlock()

	drafts := make([]graphDraft, 0, len(records))
	for i, rec := range records {
		outcome, ok := nodeOutcome(rec.Status)
		if !ok {
			continue
		}

		srcText := rec.Task
		emb := rec.Embedding
		embModel := rec.EmbeddingModel
		if len(emb) == 0 && srcText != "" && embedCli != nil {
			// Deposit-time backfill, mirroring AntiPatternStore.Upsert. A nil
			// embedder is safe: the node still lands, just without a vector,
			// and tier-3 keyword retrieval does not depend on one.
			if vec, model, err := embedCli.EmbedWithModel(ctx, srcText); err == nil && len(vec) > 0 {
				emb = vec
				embModel = model
			}
		}

		ts := rec.Timestamp
		if ts.IsZero() {
			ts = time.Now().UTC()
		}

		drafts = append(drafts, graphDraft{
			idx:   i,
			retry: rec.RetryCount,
			node: &ExperienceNode{
				NodeID:         graphNodeID(taskID, rec.StepID, i, rec.RetryCount),
				TaskID:         taskID,
				StepID:         rec.StepID,
				RoleID:         rec.RoleID,
				Capability:     rec.Capability,
				Strategy:       rec.Task,
				Action:         summarizeToolSequence(rec.Trace),
				Outcome:        outcome,
				ErrorSignal:    rec.LastError,
				ModelID:        rec.ModelID,
				FailureMode:    rec.FailureMode,
				Confidence:     rec.Confidence,
				Domain:         "", // design §4: frozen at write time; no facet yet
				Timestamp:      ts,
				SourceText:     srcText,
				Embedding:      emb,
				EmbeddingModel: embModel,
				Verified:       rec.Verified,
				Evidence:       rec.Evidence,
			},
		})
	}
	if len(drafts) == 0 {
		return nil
	}

	es.Mu.Lock()
	defer es.Mu.Unlock()

	if es.Nodes == nil {
		es.Nodes = make(map[string]*ExperienceNode, len(drafts))
	}

	// Existing edges are indexed once so a replayed task does not append the
	// same edge a second time — node writes are idempotent by ID, edges are not
	// unless deduplicated explicitly.
	edgeKeys := make(map[ExperienceEdge]struct{}, len(es.Edges))
	for _, e := range es.Edges {
		edgeKeys[e] = struct{}{}
	}
	addEdge := func(src, tgt, rel string) {
		if src == "" || tgt == "" || src == tgt {
			return
		}
		e := ExperienceEdge{SourceID: src, TargetID: tgt, Relation: rel}
		if _, seen := edgeKeys[e]; seen {
			return
		}
		edgeKeys[e] = struct{}{}
		es.Edges = append(es.Edges, e)
	}

	for _, d := range drafts {
		es.Nodes[d.node.NodeID] = d.node
	}

	// next_step: chronological within the task. Only recorded nodes are
	// chained, so a skipped step closes over rather than leaving a dangling
	// edge. Two rows carrying the same StepID are attempts of one step, not
	// successive steps — those are related by retried_after_failure below.
	for i := 1; i < len(drafts); i++ {
		prev, cur := drafts[i-1].node, drafts[i].node
		if cur.StepID != "" && cur.StepID == prev.StepID {
			continue
		}
		addEdge(prev.NodeID, cur.NodeID, "next_step")
	}

	// retried_after_failure: an attempt that is on try N>1 and succeeded was
	// preceded by a failed attempt. The predecessor is linked only when it
	// actually exists — records normally carry one row per step, so r(N-1) is
	// often not something we ever saw.
	for _, d := range drafts {
		n := d.node
		if n.Outcome != "success" || d.retry <= 0 {
			continue
		}
		prevID := graphNodeID(n.TaskID, n.StepID, d.idx, d.retry-1)
		if es.Nodes[prevID] == nil {
			continue
		}
		addEdge(prevID, n.NodeID, "retried_after_failure")
	}

	// Capacity: same 5000-cap / evict-a-quarter precedent as TaskPatterns,
	// now driven by the previously unread config value.
	if len(es.Nodes) > budget {
		type aged struct {
			id string
			ts time.Time
		}
		all := make([]aged, 0, len(es.Nodes))
		for id, n := range es.Nodes {
			// Order by last touch (write or retrieval hit), not just write time —
			// MEMORY_BELIEF_RECEIPTS P-B.
			all = append(all, aged{id: id, ts: nodeLastTouched(n)})
		}
		sort.Slice(all, func(i, j int) bool { return all[i].ts.Before(all[j].ts) })
		evict := len(all) / 4
		if evict < 1 {
			evict = 1
		}
		for i := 0; i < evict; i++ {
			delete(es.Nodes, all[i].id)
		}
		// Nodes are capped but edges were not: without this prune, evicted
		// nodes would still be referenced by edge rows that can never be
		// traversed again, so the edge slice would grow without bound.
		kept := es.Edges[:0]
		for _, e := range es.Edges {
			if es.Nodes[e.SourceID] == nil || es.Nodes[e.TargetID] == nil {
				continue
			}
			kept = append(kept, e)
		}
		es.Edges = kept
	}

	// Keep the Tier-1 index consistent. Rebuilding is O(nodes) once per task
	// completion, the same trade fmc_batch.go makes after its mutations.
	es.rebuildNodeIndexLocked()
	return nil
}
