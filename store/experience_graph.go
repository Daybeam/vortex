package store

import "time"

// ExperienceNode represents a single decision or step-execution event.
// Analogous to KOPE's "Case" — the source of truth for measured outcomes.
type ExperienceNode struct {
	NodeID      string    `json:"node_id"`
	TaskID      string    `json:"task_id"`
	StepID      string    `json:"step_id"`
	RoleID      string    `json:"role_id"`
	Capability  string    `json:"capability"`
	Strategy    string    `json:"strategy"`               // What was attempted
	Action      string    `json:"action"`                 // Code/command/tool used
	Outcome     string    `json:"outcome"`                // "success" | "failure" | "blocked"
	ErrorSignal string    `json:"error_signal,omitempty"` // Error message / diagnostic
	ModelID     string    `json:"model_id,omitempty"`     // FMC: Model that produced this outcome (ADDED 2026-09-08)
	FailureMode string    `json:"failure_mode,omitempty"` // FMC: Structured label (ADDED 2026-09-06)
	Critique    string    `json:"critique,omitempty"`     // FMC: Natural-language critique (ADDED 2026-09-06)
	Confidence  float64   `json:"confidence,omitempty"`
	Domain      string    `json:"domain,omitempty"` // topic facet (design §4: frozen at write time)
	Timestamp   time.Time `json:"timestamp"`

	// Semantic embedding for warm-context retrieval
	SourceText     string    `json:"source_text,omitempty"`
	Embedding      []float32 `json:"embedding,omitempty"`
	EmbeddingModel string    `json:"embedding_model,omitempty"`

	// P1 Evidence (ADDED 2026-12-22) — mirrors StepRecord.Verified/Evidence
	// and TaskPattern.VerifiedSampleCount, so a node produced by the runtime
	// writer carries the same "backed by execution evidence" signal its source
	// step had. Additive + omitempty: existing persisted JSON still decodes.
	// Spec: docs/completed/2026-11-27/MEMORY_TWO_TIER_KEY.md §5
	Verified bool   `json:"verified,omitempty"`
	Evidence string `json:"evidence,omitempty"`

	// Belief receipts (MEMORY_BELIEF_RECEIPTS P-B, 2026-12-26): a retrieval hit is
	// evidence the node is still useful. LastSeen moves on write and on hit, so
	// "old" means untouched rather than written long ago; node eviction orders by
	// the later of LastSeen and Timestamp. Additive + omitempty.
	LastSeen time.Time `json:"last_seen,omitempty"`

	// Belief receipts (MEMORY_BELIEF_RECEIPTS P-C, 2026-12-27): CCR injection
	// attribution. A node whose text was injected into a step prompt that then
	// SUCCEEDED is corroborated — InjectedCount is both the counter and the sample
	// size of the confidence sliding average. A step that FAILED only bumps the
	// soft counter: a failed step is not proof the injected belief caused it.
	// Additive + omitempty.
	InjectedCount        int `json:"injected_count,omitempty"`
	InjectedFailureCount int `json:"injected_failure_count,omitempty"`
}

// nodeLastTouched is the ordering time node eviction should use: the last
// retrieval hit when there has been one, else the write Timestamp
// (MEMORY_BELIEF_RECEIPTS P-B: an untouched node goes before one retrieval keeps
// surfacing).
func nodeLastTouched(n *ExperienceNode) time.Time {
	if n == nil {
		return time.Time{}
	}
	if n.LastSeen.After(n.Timestamp) {
		return n.LastSeen
	}
	return n.Timestamp
}

// ExperienceEdge represents a directed relationship between two nodes.
type ExperienceEdge struct {
	SourceID string `json:"source_id"` // Parent node
	TargetID string `json:"target_id"` // Child node
	Relation string `json:"relation"`  // "evolved_from" | "retried_after_failure" | "alternative_branch" | "next_step"
}

// ExperienceGraph is the in-memory directed graph of all experience nodes.
// Persisted to SQLite (nodes table + edges table) via ExperienceStore.
type ExperienceGraph struct {
	Nodes map[string]*ExperienceNode `json:"nodes"`
	Edges []ExperienceEdge           `json:"edges"`
}
