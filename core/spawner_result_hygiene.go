package core

import (
	"fmt"
	"hash/fnv"
	"strings"

	"github.com/daybeam/vortex/core/sieve"
	"github.com/daybeam/vortex/pkg/observability"
	"github.com/daybeam/vortex/schemas"
)

// Tool-result hygiene: what the engine does with what a tool just returned.
//
// Two problems, one file:
//   - burial: auth/login results fall out of the top of the window and the
//     model re-fetches them (sticky results are re-prepended every turn);
//   - loops: a model that permutes arguments mints a fresh call hash each time
//     and re-reads byte-identical data until MAX_TURNS_EXHAUSTED, so the
//     repetition guard keys on the CONTENT, not the arguments.
//
// Split out of spawner_tool_exec.go (file size ratchet), where it sat between
// the dispatch loop and the state struct it feeds.

// stickyToolPatterns matches tool names that produce persistent context (auth,
// login, tokens). Results from these tools are kept near the top of the context
// window to prevent burial at position N/51 (AppWorld eval finding).
var stickyToolPatterns = []string{
	"login", "auth", "get_token", "get_session", "get_user",
	"authenticate", "signin", "connect", "get_api_key", "get_credentials",
}

// isStickyResult returns true if the tool name matches a sticky pattern.
// These results are promoted to a "Persistent Context" block prepended to
// the conversation so the model always has auth/session info near the top.
func isStickyResult(toolName string) bool {
	lower := strings.ToLower(toolName)
	for _, pat := range stickyToolPatterns {
		if strings.Contains(lower, pat) {
			return true
		}
	}
	return false
}

// Result-repetition escalation thresholds. The second identical payload earns a
// nudge; the fourth is withheld, because by then the payload is already sitting
// in context two or three times and each extra copy displaces something the
// model actually needs.
const (
	resultRepetitionSteerAt = 2
	resultRepetitionStubAt  = 4
)

// steerRepeatedResult is the content-side counterpart to checkSieveGuardian.
//
// checkSieveGuardian hashes tool + arguments, so it only catches a literal
// repeat. A model that keeps the tool and permutes its arguments — query=Rent,
// query=Utilities, query=rent, page_limit=20 then 50 — mints a fresh hash on
// every call and sails through, even when the server returns byte-identical
// data. That is exactly what 4fab96f_3 did on 2026-10-19: 91 of 102 tool calls
// were re-reads of two payloads (7597 and 7380 chars) that never changed, and
// no guard fired once before MAX_TURNS_EXHAUSTED.
//
// Content is the signal the model cannot permute away. Identical bytes in means
// zero information out, whatever the arguments said.
//
// Scoped per (task, step, tool): two steps may legitimately read the same data,
// and calling that a loop would be wrong. Pollers are exempt — for them the
// same payload is not evidence of being stuck.
func (s *Spawner) steerRepeatedResult(taskID, stepID, tool, md string) string {
	if s.sieve == nil || md == "" || !sieve.IsReadTool(tool) || sieve.IsPollerTool(tool) {
		return md
	}
	n := s.sieve.ObserveResult(taskID, stepID, tool, md)
	switch {
	case n >= resultRepetitionStubAt:
		observability.GetGlobalMetrics().Inc("orchestrator.result_repetition.withheld", 1)
		s.logger.Log("EventResultRepetition", taskID, stepID, map[string]any{
			"tool":     tool,
			"count":    n,
			"chars":    len(md),
			"action":   "withheld",
			"released": len(md),
		})
		// Deliberately does NOT offer "or stop" as an alternative. An earlier
		// version did, and on 4fab96f_3 the model took it: 15 turns, 10 calls,
		// status=partial, with venmo__remind_payment_request — the only write the
		// task needed — sitting in its tool surface unused. A guard that removes
		// information has to point at the next action, not at the exit.
		return fmt.Sprintf("[%s] Identical result withheld: call #%d of this step returned the same %d characters as before, so nothing changed and re-reading cannot help. You already have this data in context. Do not call %s again in this step — take the next action the task requires with the tools you have.",
			tool, n, len(md), tool)
	case n >= resultRepetitionSteerAt:
		observability.GetGlobalMetrics().Inc("orchestrator.result_repetition.steer", 1)
		s.logger.Log("EventResultRepetition", taskID, stepID, map[string]any{
			"tool":  tool,
			"count": n,
			"chars": len(md),
		})
		return fmt.Sprintf("[RESULT REPETITION] %s returned the same %d characters as an earlier call in this step (occurrence #%d). Different arguments produced no different data — the source is not changing, so re-querying it cannot help. Work with what you already have and move on to the next action the task requires.\n\n%s",
			tool, len(md), n, md)
	}
	return md
}

// noteToolResult records the outcome of a completed call so the reason-blind
// hard cap can count "same call, same answer" instead of just "same call".
//
// Identical arguments are not by themselves evidence of a loop. `venmo__login`
// is called with the same username and password every time its access token
// expires (AppWorld expires them every 10–30 minutes at random), and each call
// returns a *different* token — a legitimate retry. Counting arguments alone
// blocked exactly that: in trial 2 of passk_20261021_074251 the model reasoned
// "refresh the access token, previous calls failed with authorization errors"
// and the args counter had already reached 4. The third element of the tuple —
// the observation — is what distinguishes a loop from a retry, which is also
// how OpenHands (action↔observation pairs) and Gemini CLI (identical content
// chunks) draw the line.
func noteToolResult(state *toolExecState, callKey, md string) {
	if state == nil || md == "" || callKey == "" {
		return
	}
	h := fnv.New64a()
	h.Write([]byte(md))
	sum := h.Sum64()
	if state.resultLastHash[callKey] == sum {
		state.resultStreak[callKey]++
		return
	}
	state.resultLastHash[callKey] = sum
	state.resultStreak[callKey] = 1
}

// prependSticky prepends a "Persistent Context" block to the conversation
// blocks if stickyContext is non-empty. This keeps auth/login results near
// the top of the context window instead of buried at position N/51.
func prependSticky(blocks []schemas.ContentBlock, stickyContext string) []schemas.ContentBlock {
	if stickyContext == "" {
		return blocks
	}
	return append([]schemas.ContentBlock{{
		Type: "text",
		Text: "## Persistent Context\n" + stickyContext,
	}}, blocks...)
}

// accumulateSticky appends new sticky results to the current sticky context,
// skipping empty strings and duplicates (by substring containment). Returns
// the updated context string.
func accumulateSticky(current string, newResults []string) string {
	// audit fix P4: use strings.Builder instead of `+=` which was O(L²) due to
	// copying the entire accumulated string on every append. The Builder
	// amortizes growth; b.String() for the dedup check is O(current) per
	// result, far cheaper than the quadratic copy chain.
	var b strings.Builder
	b.WriteString(current)
	for _, sr := range newResults {
		if sr != "" && !strings.Contains(b.String(), sr) {
			b.WriteString(sr)
			b.WriteString("\n\n")
		}
	}
	return b.String()
}

// logSERFFailureClass maps a SERF category to FailureClass and emits an
// event + metric. Bridges SERF metadata into scheduler retry/decision
// observability. Wired at both local and remote MCP error sites.
func (s *Spawner) logSERFFailureClass(taskID, stepID, toolName string, serf *SERFError) {
	if serf == nil {
		return
	}
	fc := SERFCategoryToFailureClass(serf.Category)
	s.logger.Log("EventSERFFailureClassified", taskID, stepID, map[string]any{
		"tool":          toolName,
		"serf_category": serf.Category,
		"failure_class": string(fc),
		"retryable":     serf.Retryable,
	})
	observability.GetGlobalMetrics().Inc("orchestrator.serf.failure."+string(fc), 1)
}
