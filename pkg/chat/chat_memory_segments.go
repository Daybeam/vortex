package chat

import (
	"github.com/daybeam/vortex/core"
)

// Segment summaries, and the rolling window that consumes them.
//
// §P3 of CHAT_LONG_CONTEXT_SEGMENTS_AND_FIDELITY.md, in the shape chosen on
// 2026-12-24: the summary of a sealed segment is DETERMINISTIC — extractive pruning
// of the segment's own text plus a mandatory list of its anchors (paths and numeric
// values). No model is called.
//
// Why no model, stated plainly because the plan assumed one: chat has never called an
// LLM to summarize (RollingWindowMemory.SummaryModel is nil in production and has
// never been assigned outside tests), so there was no per-turn cost to trade away.
// Wiring a model into the seal would ADD cost in exchange for fluency, and fluency is
// the half of this problem that invents things. The seam (SetSummarizer) is left
// open for an operator who later wants that trade; the default stays extractive.
//
// The anchor list is what makes "no hallucination" structural rather than aspirational:
// paths and numbers appear in the summary because they are appended to it, not because
// a model remembered to copy them.

// SegmentSummarizer is the seal-time summarizer for chat topic segments.
//
// Deterministic for a given segment: the same items always produce the same bytes, so
// a segment that does not change yields a summary that does not change — which is what
// keeps the head of the prompt cacheable across turns. The implementation lives in core
// (core.SegmentSummarizer) because the task-side FoldEngine injects the same summarizer
// (G7); this wrapper keeps the chat-side name and its tests.
func SegmentSummarizer(seg *core.MemorySegment) string {
	return core.SegmentSummarizer(seg)
}

// olderAfterSealed drops the turns a set of sealed summaries already accounts for.
//
// One MemoryItem is added per turn, so "covered items" and "turns" are the same count;
// the boundary is located by counting user messages rather than assuming a fixed
// messages-per-turn shape. Anything that does not line up (a turn with no recorded
// answer, a failed indexTurn) shifts the boundary by at most one turn, which costs a
// turn being summarised twice or left raw — not a correctness break.
func olderAfterSealed(older []ChatMessage, covered int) []ChatMessage {
	if covered <= 0 || len(older) == 0 {
		return older
	}
	seen := 0
	for i, m := range older {
		if m.Role != "user" {
			continue
		}
		if seen == covered {
			return older[i:]
		}
		seen++
	}
	return nil
}
