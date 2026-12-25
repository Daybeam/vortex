package core

import (
	"regexp"
	"strings"
)

// Summary fidelity anchors.
//
// Compressing a conversation is the one place in the product where a model is
// allowed to REWRITE text that later turns depend on, so the output has to be
// checkable. The check cannot be "did the model follow its instructions" — that is
// the thing under test — so it is a containment check against strings that are
// objectively in the input and objectively load-bearing: paths and numbers. A
// summary that silently drops `/etc/app/config.yaml` or `4500` has changed the
// answer, and no amount of prose quality makes that acceptable.
//
// This is deliberately NOT the same mechanism as ContextManager.VerifyAnchors
// (context_manager.go:301). That one verifies a DECLARED marker list (S2T,
// DecisionID, Goal:, …) — markers the task pipeline chose to protect. Here there
// is no declaration: the anchors are extracted from whatever the user actually
// wrote, because chat has no marker vocabulary. Two mechanisms, two purposes; they
// share the path pattern below so they cannot drift apart the way S5's two secret
// lists did.

// PathLikeRe matches POSIX and Windows path-like tokens.
//
// The chat package's preference extractor uses the same definition
// (pkg/chat/chat_memory.go's factPathRe aliases this one) so a path that counts as
// an anchor here counts as a path there.
var PathLikeRe = regexp.MustCompile(`(?:/[a-zA-Z0-9_./-]{3,}|[A-Za-z]:\\[a-zA-Z0-9_\\.-]{3,})`)

// summaryNumberRe matches a numeric literal: integers, decimals, thousands
// separators, and the components of a date.
var summaryNumberRe = regexp.MustCompile(`\b\d[\d.,]*\b`)

const (
	// maxSummaryNumberAnchors bounds the work and the noise: a conversation full of
	// numbers should not turn into a 200-entry checklist.
	maxSummaryNumberAnchors = 20
	// summaryNumberSurvival is how much of the numeric set must survive. Not 1.0:
	// a faithful summary legitimately says "3 retries" once where the input said it
	// four times, and rounding "about 4,500" to "4500" is not a loss.
	summaryNumberSurvival = 0.8
)

// ExtractSummaryAnchors returns the strings a summary of text must not lose:
// every distinct path, and the distinct multi-digit numeric literals (bounded,
// in first-appearance order).
func ExtractSummaryAnchors(text string) []string {
	if text == "" {
		return nil
	}
	seen := make(map[string]bool)
	var out []string
	add := func(s string) {
		if s == "" || seen[s] {
			return
		}
		seen[s] = true
		out = append(out, s)
	}
	for _, p := range PathLikeRe.FindAllString(text, -1) {
		add(strings.TrimRight(p, ".,"))
	}
	numbers := 0
	for _, n := range summaryNumberRe.FindAllString(text, -1) {
		if numbers >= maxSummaryNumberAnchors {
			break
		}
		n = strings.TrimRight(n, ".,")
		// Single digits are noise ("a 3-step plan", "step 2"): they survive by
		// accident as often as by intent, so requiring them only produces false
		// degradations.
		if len(n) < 2 || seen[n] {
			continue
		}
		add(n)
		numbers++
	}
	return out
}

// VerifySummaryFidelity reports whether compressed still contains what text says.
//
// Rules, chosen so that a correct summary passes and a lossy one fails:
//   - every path must survive, character for character;
//   - at least summaryNumberSurvival of the numeric anchors must survive.
//
// missing lists what was lost, for the log line — a degradation with no explanation
// is indistinguishable from a model failure.
func VerifySummaryFidelity(text, compressed string) (bool, []string) {
	if text == "" {
		return true, nil
	}
	if compressed == "" {
		return false, []string{"(empty)"}
	}
	anchors := ExtractSummaryAnchors(text)
	if len(anchors) == 0 {
		return true, nil
	}

	var missing []string
	numbers, numbersLost, pathsLost := 0, 0, 0
	for _, a := range anchors {
		lost := !strings.Contains(compressed, a)
		if PathLikeRe.MatchString(a) {
			if lost {
				pathsLost++
				missing = append(missing, a)
			}
			continue
		}
		numbers++
		if lost {
			numbersLost++
			missing = append(missing, a)
		}
	}
	// A path is never negotiable: losing one changes what the next turn does.
	if pathsLost > 0 {
		return false, missing
	}
	if numbers > 0 && float64(numbersLost)/float64(numbers) > 1-summaryNumberSurvival {
		return false, missing
	}
	return true, nil
}
