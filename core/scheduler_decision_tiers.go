package core

import "github.com/daybeam/vortex/schemas"

// Tier and option policy for decisions: what a public-tier submitter may choose,
// how the skip cascade trims options, and the conservative default used when
// unattended mode must answer without a human. These are pure functions over
// (decision type, options, context); they live apart from the gate's
// orchestration in scheduler_decision_gate.go.

// publicTierOptions is the set of decision options a public-tier submitter may
// choose. It mirrors validateTierChoice's public branch (tools/tools_task.go):
// keep the two in sync. Everything else (retry_with_skill:*, retry_with_context,
// escalate_model, ...) requires admin tier.
var publicTierOptions = map[string]bool{
	"skip": true, "abort": true, "retry": true, "refine_and_retry": true,
	"fulfill": true, "resume_more_turns": true, "replan": true, "create_role": true,
	// P2-3 MRTR input answers are not escalation: a public-tier task may
	// supply its own form/URL answer or cancel the input request.
	"submit": true, "accept": true, "cancel": true,
}

// PublicTierAllowsChoice reports whether the public tier may submit the given
// decision choice. The admin tier may submit anything. This is the single
// source of truth: tools.validateTierChoice (which enforces it at submit time)
// delegates here, so the engine neither OFFERS nor ACCEPTS an option the public
// tier cannot choose (AUTH-3).
func PublicTierAllowsChoice(choice string) bool { return publicTierOptions[choice] }

// filterPublicOptions drops options a public-tier submitter cannot choose
// (validateTierChoice would reject them at submit time), so the engine never
// OFFERS a choice it will refuse (AUTH-3).
//
// Carve-out: if every option is admin-only, the original list is kept. A
// decision must stay resolvable — an empty option set would dead-end the
// caller — so such decisions are, by construction, admin-resolution-only. The
// common case (a mixed list, e.g. a failure decision offering retry_with_skill:*
// alongside skip/abort/retry) is filtered normally.
func filterPublicOptions(options []string) []string {
	out := make([]string, 0, len(options))
	for _, o := range options {
		if publicTierOptions[o] {
			out = append(out, o)
		}
	}
	if len(out) == 0 {
		return options
	}
	return out
}

// filterOptionsForTier applies the skip-cascade guard and, for a non-admin
// submitter, the public-tier option filter (AUTH-3).
func filterOptionsForTier(consecutiveSkips, maxSkips int, ctx map[string]any, options []string, submitterIsAdmin bool) []string {
	options = filterSkipOptions(consecutiveSkips, maxSkips, ctx, options)
	if submitterIsAdmin {
		return options
	}
	return filterPublicOptions(options)
}

// filterSkipOptions removes "skip" from options when the skip cascade would
// make the decision useless. Two triggers:
//   - consecutiveSkips >= maxSkips: too many skips in a row, force a real choice
//   - root_cause is "capability_required" or "context_deficit": skipping won't
//     help because downstream steps need the same capability/context
//
// "abort" is always added as a last resort if "skip" is removed and no other
// terminal option remains.
func filterSkipOptions(consecutiveSkips, maxSkips int, ctx map[string]any, options []string) []string {
	removeSkip := false
	if consecutiveSkips >= maxSkips {
		removeSkip = true
	}
	if rootCause, ok := ctx["root_cause"].(string); ok {
		if rootCause == "capability_required" || rootCause == "context_deficit" {
			removeSkip = true
		}
	}
	if !removeSkip {
		return options
	}
	filtered := make([]string, 0, len(options))
	for _, o := range options {
		if o != "skip" {
			filtered = append(filtered, o)
		}
	}
	hasAbort := false
	for _, o := range filtered {
		if o == "abort" {
			hasAbort = true
			break
		}
	}
	if !hasAbort && len(filtered) > 0 {
		filtered = append(filtered, "abort")
	}
	return filtered
}

// defaultNonInteractiveChoice returns the conservative default choice to use
// when NonInteractive mode must resolve a decision without a human, or
// ("", false) if the decision type must NOT be auto-resolved.
//
// Preference chain: skip → retry → refine_and_retry → abort.
// "skip" is preferred (conservative: don't kill the whole task) but may be
// filtered out by the cascade guard or scenario-aware filtering. When "skip"
// is unavailable, we fall back to "retry" (fresh attempt), then
// "refine_and_retry" (attempt with feedback), then "abort" (give up).
// human_approval_required is deliberately excluded — it is an explicit safety
// gate and must always wait for a human, even unattended.
func defaultNonInteractiveChoice(dtype schemas.DecisionType, options []string) (string, bool) {
	var preferences []string
	switch dtype {
	case schemas.DecisionStepFailed, schemas.DecisionCapabilityRequired,
		schemas.DecisionLowConfidence, schemas.DecisionEnvironmentMissing,
		schemas.DecisionDelegationRequired, schemas.DecisionUpstreamInsufficient,
		schemas.DecisionBudgetExhausted:
		preferences = []string{"skip", "retry", "refine_and_retry", "abort"}
	case schemas.DecisionMaxTurnsExhausted:
		preferences = []string{"resume_more_turns", "refine_and_retry", "skip", "abort"}
	case schemas.DecisionAutonomousAbortRequested:
		preferences = []string{"continue"}
	case schemas.DecisionAuthRequired:
		// A login cannot be performed unattended and a credential must never be
		// invented, so the only safe automatic answer is to stop.
		preferences = []string{"abort"}
	case schemas.DecisionHumanApprovalRequired:
		// Only reached when AllowHumanApprovalAutoResolve is true (the early
		// return in resolveNonInteractiveDecision blocks this otherwise).
		// Conservative default: "abort" — don't do the thing that needed
		// approval. Fall back to "skip" if abort is unavailable.
		preferences = []string{"abort", "skip"}
	case schemas.DecisionSideEffectReplay:
		// A zombie resume of a step with side_effect=true. Unattended, replaying
		// could duplicate an external write and "mark_complete" claims a success
		// nobody verified, so the only safe answers are to skip the step or stop.
		preferences = []string{"skip", "abort"}
	case schemas.DecisionGoalChangeRequested:
		// A charter change is a human act. Unattended, refuse it rather than let
		// a drifted goal rewrite the task's own terms.
		preferences = []string{"reject", "cancel", "abort"}
	default:
		return "", false
	}
	for _, want := range preferences {
		for _, o := range options {
			if o == want {
				return want, true
			}
		}
	}
	return "", false
}
