package core

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/daybeam/vortex/core/obs"
	"github.com/daybeam/vortex/providers"
	"github.com/daybeam/vortex/schemas"
)

// Deciders: who is asked to resolve a blocked decision without a human.
//
// Three mechanisms, in escalation order of cost: System One (cheap heuristic,
// 3s timeout, confidence-gated), the configured decider role (an LLM call), and
// the structured decider (JSON per ResponseSchema for form/free_text/edit kinds).
// Split out of scheduler_decision_gate.go (file size ratchet): the gate decides
// *when* to ask, this file decides *whom* to ask and how to parse the answer.

// spawnDecider asks the configured decider role to choose an option for a
// blocked decision. Returns (choice, true) if the decider picked a valid
// option, or ("", false) on any error or invalid response.
func (s *DirectedEngine) spawnDecider(
	roleID, taskID, stepID string,
	dtype schemas.DecisionType,
	ctx map[string]any,
	options []string,
	submitterIsAdmin bool,
	ownerID string,
) (string, bool) {
	prompt := fmt.Sprintf(`You are a decision arbiter. A workflow step has blocked and requires a decision.

Decision type: %s
Decision context: %v
Available options: %s

Choose exactly ONE option from the list above. Respond with ONLY the option name, nothing else.`,
		dtype, ctx, strings.Join(options, ", "))

	res, err := s.spawner.Spawn(s.lifecycleCtx, &SpawnRequest{
		TaskID:      taskID,
		StepID:      stepID + "_decider",
		RoleID:      roleID,
		Task:        prompt,
		RoutingMode: schemas.RoutingModeLegacy,
		// The decider is an internal sub-spawn of the task whose step blocked.
		// Without this it is judged a public caller and any role bound to an MCP
		// without an explicit mount_policy is rejected outright — which is what
		// turned every `decision_required(step_failed)` into a 1 ms
		// `infrastructure_failure` and left the task wedged forever (2026-10-26).
		SubmitterIsAdmin: submitterIsAdmin,
		OwnerID:          ownerID, // inherit owning graph's owner (2026-10-27 OAUTH §8.1)
	})
	if err != nil || res == nil {
		// audit L-N10: Spawn can return (nil, nil) e.g. when an external
		// interceptor short-circuits. Without this guard, res.Output.Result
		// panics with nil deref — the goroutine exits silently via
		// goBackground's recover, and the decision deadlocks forever in
		// NonInteractive mode (no human to resolve it).
		return "", false
	}
	text := strings.TrimSpace(strings.ToLower(fmt.Sprintf("%v", res.Output.Result)))
	for _, opt := range options {
		if strings.ToLower(opt) == text {
			return opt, true
		}
	}
	// Fuzzy (audit M2, 2026-11-05): response contains the option as a whole
	// word. The former strings.Contains check matched "skip" inside "skipping",
	// so a decider text like "I recommend abort because skipping would lose
	// progress" returned "skip" (iteration order, not decider intent). Use
	// word-boundary matching and prefer the longest matching option so the
	// most specific choice wins when several options appear as whole words.
	var bestMatch string
	for _, opt := range options {
		lo := strings.ToLower(opt)
		if containsWord(text, lo) && len(lo) > len(bestMatch) {
			bestMatch = opt
		}
	}
	if bestMatch != "" {
		return bestMatch, true
	}
	return "", false
}

// spawnStructuredDecider asks the decider role to produce a structured answer
// for a non-choice decision (kind=form|free_text|edit). The decider receives
// the ResponseSchema and must output JSON: {"choice":"<option>","response":{...}}.
// Returns (choice, payload, true) on success, or ("", "", false) on any error.
// See docs/plan/mcp-interaction-boundary-revision.md §6 v1.3.
func (s *DirectedEngine) spawnStructuredDecider(
	roleID, taskID, stepID string,
	dtype schemas.DecisionType,
	ctx map[string]any,
	options []string,
	responseSchema map[string]any,
	submitterIsAdmin bool,
	ownerID string,
) (string, string, bool) {
	schemaJSON, _ := json.Marshal(responseSchema)
	prompt := fmt.Sprintf(`You are a decision arbiter. A workflow step has blocked and requires structured input.

Decision type: %s
Decision context: %v
Available options: %s
Response schema: %s

Choose exactly ONE option from the list above and provide a response object that satisfies the schema.
Output ONLY valid JSON in this exact format: {"choice":"<option_name>","response":{...}}
Do not include any text outside the JSON object.`,
		dtype, ctx, strings.Join(options, ", "), string(schemaJSON))

	res, err := s.spawner.Spawn(s.lifecycleCtx, &SpawnRequest{
		TaskID:           taskID,
		StepID:           stepID + "_decider_struct",
		RoleID:           roleID,
		Task:             prompt,
		RoutingMode:      schemas.RoutingModeLegacy,
		SubmitterIsAdmin: submitterIsAdmin,
		OwnerID:          ownerID,
	})
	if err != nil || res == nil {
		return "", "", false
	}

	raw := strings.TrimSpace(fmt.Sprintf("%v", res.Output.Result))
	// Extract JSON from the response (the decider may wrap it in markdown).
	raw = extractJSON(raw)
	if raw == "" {
		return "", "", false
	}

	var parsed struct {
		Choice   string         `json:"choice"`
		Response map[string]any `json:"response"`
	}
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return "", "", false
	}

	// Validate choice is in options.
	for _, opt := range options {
		if opt == parsed.Choice {
			payloadBytes, _ := json.Marshal(parsed.Response)
			return opt, string(payloadBytes), true
		}
	}
	return "", "", false
}

// extractJSON finds the first JSON object in s, handling markdown code fences
// and leading/trailing prose. Returns the JSON substring or "" if none found.
func extractJSON(s string) string {
	// Strip markdown code fences.
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "```") {
		// Remove first line (```json or ```).
		if idx := strings.Index(s, "\n"); idx >= 0 {
			s = s[idx+1:]
		}
		s = strings.TrimSuffix(strings.TrimSpace(s), "```")
		s = strings.TrimSpace(s)
	}
	// Find first { and last }.
	start := strings.Index(s, "{")
	end := strings.LastIndex(s, "}")
	if start < 0 || end < 0 || end <= start {
		return ""
	}
	return s[start : end+1]
}

// containsWord reports whether s contains word as a whole word (bounded by
// non-word characters or string edges). Both inputs must be lowercased.
// audit M2: replaces strings.Contains in the decider fuzzy fallback so option
// substrings embedded in larger words (e.g. "skip" in "skipping") don't match.
func containsWord(s, word string) bool {
	if word == "" {
		return false
	}
	idx := 0
	for idx <= len(s)-len(word) {
		i := strings.Index(s[idx:], word)
		if i < 0 {
			return false
		}
		start := idx + i
		end := start + len(word)
		leftBoundary := start == 0 || !isWordChar(s[start-1])
		rightBoundary := end == len(s) || !isWordChar(s[end])
		if leftBoundary && rightBoundary {
			return true
		}
		idx = end
	}
	return false
}

// isWordChar reports whether b is a word character (alnum or underscore), the
// set excluded from word boundaries by containsWord.
func isWordChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '_'
}

// askSystemOneForDecision uses the System One decision model to pick an option
// for a blocked decision. Returns (choice, confidence, true) if the model
// picked a valid option with sufficient confidence, or ("", 0, false) on any
// error or low confidence. The call has a 3s timeout — on timeout or error,
// the caller falls back to the LLM decider or conservative defaults.
//
// Every outcome emits an EventDecisionAutoResolved trace event carrying the
// numeric confidence and decision_id, so global_trajectory.jsonl can build a
// reliability diagram (confidence vs downstream gold label — deterministic
// verifier / human approval) to audit MinConfidence thresholds against the
// real traffic distribution instead of trusting vendor-reported ECE.
func (s *DirectedEngine) askSystemOneForDecision(
	taskID, decID, stepID string,
	dtype schemas.DecisionType,
	decisionCtx map[string]any,
	options []string,
) (string, float64, bool) {
	state := fmt.Sprintf("Task %s step %s blocked. Decision type: %s. Context: %v. Available options: %s.",
		taskID, stepID, dtype, decisionCtx, strings.Join(options, ", "))

	questions := map[string]any{
		"q1": map[string]any{
			"type":     "choice",
			"question": "What should the engine do?",
			"options":  options,
		},
	}

	req := providers.CompleteRequest{
		User:        state,
		Model:       s.systemOneCfg.Model,
		MaxTokens:   256,
		Constraints: map[string]any{"questions": questions},
	}

	ctx, cancel := context.WithTimeout(s.lifecycleCtx, 3*time.Second)
	defer cancel()

	resp, err := s.systemOneProvider.Complete(ctx, req)
	if err != nil {
		s.logger.LogWithConfidence(obs.EventDecisionAutoResolved, taskID, stepID, 0, map[string]any{
			"decision_id": decID,
			"outcome":     "systemone_error",
			"error":       err.Error(),
		})
		return "", 0, false
	}

	minConf := s.systemOneCfg.MinConfidence
	if minConf == 0 {
		minConf = 0.5
	}

	for _, tc := range resp.ToolCalls {
		if tc.Name != "q1" {
			continue
		}
		choice, _ := tc.Arguments["choice"].(string)
		confidence, _ := tc.Arguments["confidence"].(float64)
		if confidence < minConf {
			s.logger.LogWithConfidence(obs.EventDecisionAutoResolved, taskID, stepID, confidence, map[string]any{
				"decision_id":    decID,
				"outcome":        "systemone_low_confidence",
				"picked":         choice,
				"min_confidence": minConf,
			})
			return "", confidence, false
		}
		for _, opt := range options {
			if opt == choice {
				s.logger.LogWithConfidence(obs.EventDecisionAutoResolved, taskID, stepID, confidence, map[string]any{
					"decision_id":    decID,
					"outcome":        "systemone_resolved",
					"choice":         opt,
					"min_confidence": minConf,
				})
				return opt, confidence, true
			}
		}
		// Model picked an option outside the offered set — treat as error-grade.
		s.logger.LogWithConfidence(obs.EventDecisionAutoResolved, taskID, stepID, confidence, map[string]any{
			"decision_id": decID,
			"outcome":     "systemone_invalid_choice",
			"picked":      choice,
		})
		return "", confidence, false
	}
	// No q1 answer in ToolCalls.
	s.logger.Log(obs.EventDecisionAutoResolved, taskID, stepID, map[string]any{
		"decision_id": decID,
		"outcome":     "systemone_no_answer",
	})
	return "", 0, false
}
