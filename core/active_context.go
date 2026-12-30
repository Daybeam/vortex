package core

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/daybeam/vortex/store"
)

// ContextTier represents the priority level of context injection.
type ContextTier int

const (
	ContextHot  ContextTier = iota // Required: current task spec, step input, latest error
	ContextWarm                    // Relevant: matched experience nodes (successes + failures)
	ContextCold                    // Background: SOPs, role cookbooks, skill index
)

// ActiveContextAssembler rebuilds the prompt before each step execution.
type ActiveContextAssembler struct {
	Graph       store.IExperienceStore
	EmbedClient store.IEmbeddingClient
	TokenBudget int // total token budget for context injection
}

func NewActiveContextAssembler(gs store.IExperienceStore, ec store.IEmbeddingClient, budget int) *ActiveContextAssembler {
	return &ActiveContextAssembler{
		Graph:       gs,
		EmbedClient: ec,
		TokenBudget: budget,
	}
}

// WarmManifest records the identity of what the Warm tier actually injected
// (CCR design, docs/completed/2026-12-20/CONTEXT_COMPOSITION_RECEIPT.md §2.1). It is a pure
// side-channel: Assemble's output string is unchanged.
type WarmManifest struct {
	// ExperienceNodeIDs lists the NodeIDs (store/experience_graph.go) of the
	// experience nodes whose text was written into the prompt.
	ExperienceNodeIDs []string
	// AntiPatternCount is the number of anti-pattern entries injected.
	AntiPatternCount int
	// EmbedModel is the embedding model used for the retrieval query (the
	// second return of EmbedWithModel, previously discarded at :77). Drift
	// anchor only — retrieval is not deterministic.
	EmbedModel string
}

// Assemble builds the context string for a step execution.
// Called by executeStep() before spawning the sub-agent.
func (a *ActiveContextAssembler) Assemble(
	ctx context.Context, // L-2.1: propagated ctx for cancellation
	taskSpec string, // Hot: current task description
	stepInput string, // Hot: current step input
	latestError string, // Hot: error from previous attempt (if retrying)
	capability string, // Warm: for graph retrieval
	roleID string, // Cold: for role cookbook lookup
) string {
	s, _ := a.AssembleWithManifest(ctx, taskSpec, stepInput, latestError, capability, roleID)
	return s
}

// AssembleWithManifest is Assemble plus the Warm-tier injection manifest.
// The returned string is byte-identical to Assemble's.
func (a *ActiveContextAssembler) AssembleWithManifest(
	ctx context.Context, // L-2.1: propagated ctx for cancellation
	taskSpec string, // Hot: current task description
	stepInput string, // Hot: current step input
	latestError string, // Hot: error from previous attempt (if retrying)
	capability string, // Warm: for graph retrieval
	roleID string, // Cold: for role cookbook lookup
) (string, WarmManifest) {
	var manifest WarmManifest
	var sb strings.Builder

	// === HOT CONTEXT (always injected) ===
	// D-PROMPT-3 fix (§4.3): truncate taskSpec in ActiveContext to avoid
	// duplicating the full task text that already appears in the user message.
	// The full spec is in req.Task (user side); ActiveContext keeps a brief
	// summary for system-side context.
	sb.WriteString("## Current Task\n")
	if r := []rune(taskSpec); len(r) > 200 {
		sb.WriteString(string(r[:200]))
		sb.WriteString("...(see user message for full task spec)")
	} else {
		sb.WriteString(taskSpec)
	}
	sb.WriteString("\n\n## Current Step\n")
	sb.WriteString(stepInput)
	if latestError != "" {
		sb.WriteString("\n\n## Previous Error\n")
		sb.WriteString(latestError)
	}

	// === WARM CONTEXT (graph-aware retrieval, token-budgeted) ===
	if a.Graph != nil {
		warmBudget := a.TokenBudget / 2 // 50% for warm context
		// audit L5: bounded context prevents embedding/retrieval from hanging
		// L-2.1: derive from propagated ctx so cancellation propagates
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		var query []float32
		if a.EmbedClient != nil {
			// Compute embedding for the current state (input + error).
			// CCR §2.1: keep the model name as a drift anchor.
			emb, embedModel, err := a.EmbedClient.EmbedWithModel(ctx, stepInput+" "+latestError)
			if err == nil {
				query = emb
				manifest.EmbedModel = embedModel
			}
		}

		nodes := a.Graph.RetrieveRelevantExperience(ctx, query, capability, latestError, "", warmBudget)
		if len(nodes) > 0 {
			sb.WriteString("\n\n" + MarkerLearnedExperience + "\n")
			for _, n := range nodes {
				// CCR §2.1: record the identity of every injected node.
				manifest.ExperienceNodeIDs = append(manifest.ExperienceNodeIDs, n.NodeID)
				if n.Outcome == "failure" {
					if n.FailureMode != "" {
						sb.WriteString(fmt.Sprintf("## Known Pitfall (Failure Mode: %s)\n", n.FailureMode))
						sb.WriteString(fmt.Sprintf("- Task Pattern: %s\n", n.SourceText))
						sb.WriteString(fmt.Sprintf("- Wrong Approach: %s\n", n.Strategy))
						if n.Critique != "" {
							sb.WriteString(fmt.Sprintf("- Critique: %s\n\n", n.Critique))
						}
					} else {
						sb.WriteString(fmt.Sprintf("- ⚠️ Failure: %s → error: %s (avoid this path)\n",
							n.Strategy, n.ErrorSignal))
					}
				} else {
					sb.WriteString(fmt.Sprintf("- ✅ Success: %s (confidence: %.2f)\n",
						n.Strategy, n.Confidence))
				}
			}
		}

		// === TIER 3: AntiPatterns (Protected Zone) ===
		aps := a.Graph.QueryRelevantAntiPatterns(stepInput+" "+latestError, 3)
		manifest.AntiPatternCount = len(aps)
		if len(aps) > 0 {
			sb.WriteString("\n\n" + MarkerHistoricalPitfall + "\n")
			for _, p := range aps {
				sb.WriteString(fmt.Sprintf("- ⚠️ Anti-Pattern: %s\n", p.AntiPattern))
				sb.WriteString(fmt.Sprintf("  Symptom: %s\n", p.Symptom))
				sb.WriteString(fmt.Sprintf("  Correct Action: %s\n", p.CorrectPattern))
			}
		}
	}

	// === COLD CONTEXT (fills remaining budget) ===
	// SOPs, role cookbook, and skill index lookup are intentionally not
	// included here yet — they require ContextArchive or specialized lookup
	// infrastructure planned for a future phase.

	return sb.String(), manifest
}
