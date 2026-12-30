package providers

import (
	"sort"
	"strings"
)

// Helpers for the OpenAI-compatible stream/response shapes that differ between
// gateways. Each one exists because a specific proxy sent something legal-but-
// different and the old code either dropped data or reported the wrong thing.

// sortedToolCallIndexes returns the map's keys in ascending order.
//
// Tool-call indices are per-message ordinals, not a dense range: a gateway is
// allowed to emit {0, 2} (a filtered parallel call, or a bug it does not
// report). Walking 0..n-1 therefore loses calls, and losing a tool call is
// invisible to the caller — the model appears to have asked for less than it
// did.
func sortedToolCallIndexes(m map[int]*streamingToolCall) []int {
	idx := make([]int, 0, len(m))
	for i := range m {
		idx = append(idx, i)
	}
	sort.Ints(idx)
	return idx
}

// streamErrorText renders the inner shape of an embedded error frame so the
// message is not a bare "" when a gateway fills only `type`, and not a bare
// type when it fills only `message`.
func streamErrorText(message, kind string) string {
	message = strings.TrimSpace(message)
	kind = strings.TrimSpace(kind)
	switch {
	case message == "" && kind == "":
		return "gateway sent an error frame with no message or type"
	case message == "":
		return kind
	case kind == "":
		return message
	default:
		return kind + ": " + message
	}
}
