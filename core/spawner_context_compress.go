package core

import (
	"github.com/daybeam/vortex/config"
	"github.com/daybeam/vortex/providers"
	"github.com/daybeam/vortex/schemas"
)

// Prompt-budget compression: how big the history may be before a provider call,
// how that size is estimated, and what gets cut when it does not fit.
//
// Split out of spawner_utils.go (file size ratchet). This cluster is the only
// place that decides what the model is allowed to see when the context window is
// tight, and every bug in it has been silent (see the Iron Rule notes below), so
// it deserves to be read as one unit rather than buried among tool-failure
// helpers.

// contextCompressResult reports what compressUserBlocksToBudget did, so the
// caller can emit exactly one event whether or not anything was dropped.
// A silent no-op is indistinguishable from "the guard never ran" — that is
// precisely how three previous keyword fixes (eval §8.48.7 / §9.3) shipped
// without ever being exercised (Iron Rule 51-3).
type contextCompressResult struct {
	Blocks    []schemas.ContentBlock
	Before    int
	After     int
	BeforeTok int
	AfterTok  int
	Dropped   int
	Changed   bool
	Reason    string // "" when Changed; otherwise why nothing was dropped
}

const (
	contextCompressKeepFirst = 2
	contextCompressKeepLast  = 6
	// truncatePasses bounds the truncate-the-biggest-block loop. Each pass
	// halves the block, so 6 passes is a 64x reduction — far beyond any real
	// prompt, and a hard stop against an oscillating estimator.
	truncatePasses = 6
)

// contextInputBudget returns the number of prompt tokens the history must fit
// into before the next provider call: window minus the reply reserve minus this
// call's max_tokens, with a safety margin.
//
// The margin is not decoration. providers.EstimateTokens is known to UNDERSTATE
// JSON/schema-heavy prompts by >=17.6% (Iron Rule 15), so a request trimmed to fit
// "exactly" still 400s. 0.85 is the smallest margin that covers that measured
// gap; tightening it needs a fresh measurement, not a guess.
func (s *Spawner) contextInputBudget(pCfg *config.ProviderConfig, req *SpawnRequest) int {
	if pCfg == nil {
		return 0
	}
	win := pCfg.MaxContextWindow
	if win <= 0 {
		return 0
	}
	reserve := pCfg.GetReserveTokens()
	if out := s.spawnOutputBudget(req); reserve < out {
		reserve = out
	}
	budget := win - reserve
	if budget <= 0 {
		return 0
	}
	return budget * 85 / 100
}

// estimateBlocksTokens sums the provider-facing estimate for every block.
// Uses providers.EstimateTokens (CJK-aware) rather than len(text)/4 so the
// budget check shares one unit with the rest of the engine (Iron Rule 15).
func estimateBlocksTokens(blocks []schemas.ContentBlock) int {
	total := 0
	for i := range blocks {
		total += providers.EstimateTokens(blocks[i].Text)
	}
	return total
}

// truncateBlockText keeps the head and the tail of text and replaces the
// middle with the compression marker, cutting on rune (not byte) boundaries so
// CJK payloads never produce invalid UTF-8.
func truncateBlockText(text string, keepChars int) string {
	r := []rune(text)
	if len(r) <= keepChars {
		return text
	}
	if keepChars < 0 {
		keepChars = 0
	}
	head := keepChars * 6 / 10
	tail := keepChars - head
	return string(r[:head]) + "\n" + MarkerHistoryCompressed + "\n" + string(r[len(r)-tail:])
}

// compressUserBlocksToBudget shrinks the conversation history so that its
// estimated token count fits budgetTokens. It always returns a usable slice.
//
// History (Iron Rule 51, 2026-10-27): the previous compressUserBlocks keyed on BLOCK
// COUNT — `len(blocks) <= 10 ⇒ return nil` — and the caller treated nil as
// "nothing to do". Two failures followed, both observed on aw19:
//   - Squeeze collapsed userBlocks to a single block, so len == 1 and this
//     function returned nil on EVERY context-limit 400; the step then died
//     with no event at all (EventContextCompressed count = 0 for 51 turns);
//   - even when it did fire it dropped by position, not by size, so one huge
//     tool-result block could survive and the retry 400'd again.
//
// The budget version fixes both: it never returns nil, it drops middle blocks
// until the estimate fits, and if the retained set still does not fit it
// truncates the largest retained block.
func compressUserBlocksToBudget(blocks []schemas.ContentBlock, budgetTokens int) contextCompressResult {
	if blocks == nil {
		blocks = []schemas.ContentBlock{} // never hand the caller a nil slice
	}
	res := contextCompressResult{Blocks: blocks, Before: len(blocks), After: len(blocks)}
	res.BeforeTok = estimateBlocksTokens(blocks)
	res.AfterTok = res.BeforeTok

	if len(blocks) == 0 {
		res.Reason = "empty"
		return res
	}

	// No budget information (MaxContextWindow unset): fall back to the legacy
	// positional rule so behaviour only ever loosens, never silently disables.
	if budgetTokens <= 0 {
		if len(blocks) <= contextCompressKeepFirst+contextCompressKeepLast {
			res.Reason = "no_budget"
			return res
		}
		out := make([]schemas.ContentBlock, 0, contextCompressKeepFirst+contextCompressKeepLast+1)
		out = append(out, blocks[:contextCompressKeepFirst]...)
		out = append(out, schemas.ContentBlock{Text: MarkerHistoryCompressed})
		out = append(out, blocks[len(blocks)-contextCompressKeepLast:]...)
		res.Blocks = out
		res.After = len(out)
		res.Dropped = len(blocks) - len(out) + 1 // +1: the marker is not history
		res.AfterTok = estimateBlocksTokens(out)
		res.Changed = true
		return res
	}

	if res.BeforeTok <= budgetTokens {
		res.Reason = "under_budget"
		return res
	}

	// Drop the middle, keep the first (task framing) and last (recency) blocks.
	if len(blocks) > contextCompressKeepFirst+contextCompressKeepLast {
		out := make([]schemas.ContentBlock, 0, contextCompressKeepFirst+contextCompressKeepLast+1)
		out = append(out, blocks[:contextCompressKeepFirst]...)
		out = append(out, schemas.ContentBlock{Text: MarkerHistoryCompressed})
		out = append(out, blocks[len(blocks)-contextCompressKeepLast:]...)
		res.Dropped = len(blocks) - (contextCompressKeepFirst + contextCompressKeepLast)
		res.Blocks = out
		res.After = len(out)
		res.AfterTok = estimateBlocksTokens(out)
		res.Changed = true
	}

	// Still over budget: shrink the largest retained block. This is the case the
	// positional rule could never handle — one fat tool result.
	//
	// The keep-length is found by binary search on the rune length rather than a
	// single halving pass: truncateBlockText also inserts the marker (~18
	// tokens), so a proportional cut can land just over the budget and the
	// marker cost then makes "cut more" oscillate. Searching the largest length
	// whose estimate still fits is exact and terminates.
	for pass := 0; pass < truncatePasses && res.AfterTok > budgetTokens; pass++ {
		idx, biggest := -1, 0
		for i := range res.Blocks {
			if res.Blocks[i].Text == MarkerHistoryCompressed {
				continue
			}
			if n := providers.EstimateTokens(res.Blocks[i].Text); n > biggest {
				idx, biggest = i, n
			}
		}
		if idx < 0 || biggest == 0 {
			break
		}
		others := res.AfterTok - biggest
		allowed := budgetTokens - others // token budget left for this block
		if allowed < 0 {
			allowed = 0
		}
		orig := res.Blocks[idx].Text
		runes := []rune(orig)
		lo, hi := 0, len(runes)
		for lo < hi {
			mid := (lo + hi + 1) / 2
			if providers.EstimateTokens(truncateBlockText(orig, mid)) <= allowed {
				lo = mid
			} else {
				hi = mid - 1
			}
		}
		newText := truncateBlockText(orig, lo)
		if providers.EstimateTokens(newText) >= biggest {
			break // no progress — stop rather than spin
		}
		res.Blocks[idx].Text = newText
		res.Changed = true
		res.AfterTok = estimateBlocksTokens(res.Blocks)
	}

	if !res.Changed {
		res.Reason = "no_middle"
	}
	return res
}
