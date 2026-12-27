package core

import "strings"

// SegmentSummarizer is the deterministic, extractive seal-time summarizer for topic
// segments. Chat and the task side share this one implementation (G7 of
// CHAT_LONG_CONTEXT_SEGMENTS_AND_FIDELITY.md): a segment that does not change always
// yields the same bytes, and the segment's paths/numbers are APPENDED as anchors rather
// than left to a model to remember — "no hallucination" by construction.
//
// Budgets: the extractive body is cut BEFORE the anchors are appended, so truncation can
// never drop an anchor.
const (
	// segmentSummaryBodyMaxChars bounds the extractive part.
	segmentSummaryBodyMaxChars = 600
	// maxAnchorsInSegmentSummary keeps one busy segment from turning its summary into a
	// wall of identifiers.
	maxAnchorsInSegmentSummary = 12
)

// SegmentSummarizer returns the seal-time summary of seg.
//
// Without a summarizer the SegmentManager falls back to the title→lastID placeholder and
// FoldEngine to "[seg_x] N items folded. Topic: T" — neither says anything the reader
// could not already see in the title. This one summarizes the segment's own text
// (ApplySemanticPruning) and carries anchors.
func SegmentSummarizer(seg *MemorySegment) string {
	if seg == nil {
		return ""
	}
	texts := seg.Texts()
	text := strings.Join(texts, "\n\n")

	body := strings.TrimSpace(ApplySemanticPruning(text))
	if body == "" {
		body = seg.TopicTitle
	}
	if len(body) > segmentSummaryBodyMaxChars {
		body = strings.TrimSpace(body[:segmentSummaryBodyMaxChars]) + "…"
	}

	anchors := ExtractSummaryAnchors(text)
	if len(anchors) == 0 {
		return body
	}
	if len(anchors) > maxAnchorsInSegmentSummary {
		anchors = anchors[:maxAnchorsInSegmentSummary]
	}
	return body + "\nAnchors: " + strings.Join(anchors, ", ")
}
