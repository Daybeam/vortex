package core

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/daybeam/vortex/core/obs"
	"github.com/daybeam/vortex/pkg/observability"
	"github.com/daybeam/vortex/schemas"
)

// scheduler_decision_gate.go — Phase 4: Decision gate and autonomous abort.
// Extracted from scheduler_decision.go per GOD_CLASS_REFLECTION_EXECUTION_PLAN.md.
// Contains: addDecision, RequestAutonomousAbort, maybeBlock,
// handleDelegationRequired, handleDefaultFailure.

// DelegationKind* disambiguates the three situations that all surface as
// DecisionDelegationRequired. They demand opposite reactions from a caller, so
// without an explicit discriminator a consumer has to guess from the shape of
// the context — and guessing wrong means either fulfilling a request to split a
// step (nonsense payload) or skipping a step whose answer only the caller could
// have produced (guaranteed zero reward).
//
//	external_subagent — the engine has delegated the step's *answer* to whoever
//	  called it. Context carries a prompt envelope (system_prompt/user_prompt/
//	  tool_definitions); the caller runs it and returns via
//	  FulfillStep / submit_decision(choice="fulfill").
//	dag_surgery — the step overflowed the model's context and the caller should
//	  split it. Context carries error/action_required and NO prompt; fulfilling
//	  it is meaningless, the only sensible answers are skip/abort/rewrite_dag.
//	plan — the engine has delegated the *plan itself* to the caller (planner-first).
//	  Context carries only system_prompt/user_prompt from buildPlanDelegationPrompt
//	  (core/scheduler_planner.go:67), no tool_definitions. The caller answers with
//	  {"steps":[...]} through the same fulfill call, which branches on this kind and
//	  routes the payload to ParsePlanDAG + graph surgery instead of writing an output
//	  (core/scheduler_status.go:392). The host-facing tool description names this
//	  payload shape alongside the external_subagent and dag_surgery contracts.
const (
	DelegationKindExternalSubagent = "external_subagent"
	DelegationKindDAGSurgery       = "dag_surgery"
	// DelegationKindPlan (D5 P1b, DELEGATION_HANDOVER_REDESIGN.md §4.5):
	// the planner's prompt is delegated to the host. The host produces a
	// plan ({"steps":[...]}), and the orchestrator injects it via
	// ParsePlanDAG + mutateGraphTopologyLocked. This is the "multi-step
	// prompt" correct form: plan by host, DAG by orchestrator.
	DelegationKindPlan = "plan"
)

func (s *DirectedEngine) handleDelegationRequired(graph *schemas.TaskGraph, step *schemas.Step, output schemas.SubagentOutput) {
	s.Mu.Lock()
	step.Status = schemas.StepBlocked
	s.Mu.Unlock()
	s.addDecision(graph, step, schemas.DecisionDelegationRequired, map[string]any{
		"kind":    DelegationKindExternalSubagent,
		"prompt":  output.Result,
		"role_id": step.RoleID,
	}, []string{"fulfill", "skip", "abort"})
}

func (s *DirectedEngine) handleDefaultFailure(graph *schemas.TaskGraph, step *schemas.Step) {
	s.Mu.Lock()
	step.Status = schemas.StepFailed // audit C-9: protect 2-word string write
	s.Mu.Unlock()
	s.maybeBlock(graph, step)
}

func (s *DirectedEngine) maybeBlock(graph *schemas.TaskGraph, step *schemas.Step) {
	s.Mu.Lock()
	fallback := graph.FallbackFor(step.ID)
	if fallback != nil {
		fallback.Status = schemas.StepPending // audit C-9
		s.Mu.Unlock()
		return
	}
	// Block any dependents — use PendingDependentsOf for reverse lookup
	// (audit 2026-12-09: was O(n×m) inline scan, now centralized method).
	for _, depID := range graph.PendingDependentsOf(step.ID) {
		if other, ok := graph.Steps[depID]; ok && other.Status == schemas.StepPending {
			other.Status = schemas.StepBlocked // audit C-9
		}
	}
	s.Mu.Unlock() // release before addDecision which takes its own Lock
	s.addDecision(graph, step, schemas.DecisionStepFailed, map[string]any{
		"last_error":  step.LastError,
		"retry_count": step.RetryCount,
	}, []string{"skip", "abort"})
}

func (s *DirectedEngine) addDecision(
	graph *schemas.TaskGraph,
	step *schemas.Step,
	dtype schemas.DecisionType,
	ctx map[string]any,
	options []string,
) {
	s.addDecisionInternal(graph, step, dtype, ctx, options, true)
}

// addInputDecision creates an MRTR input decision WITHOUT auto-resolution:
// the step goroutine is synchronously waiting for the answer, so a decider
// racing the human would consume the decision out from under that waiter.
func (s *DirectedEngine) addInputDecision(
	graph *schemas.TaskGraph,
	step *schemas.Step,
	dtype schemas.DecisionType,
	ctx map[string]any,
	options []string,
) *schemas.Decision {
	return s.addDecisionInternal(graph, step, dtype, ctx, options, false)
}

func (s *DirectedEngine) addDecisionInternal(
	graph *schemas.TaskGraph,
	step *schemas.Step,
	dtype schemas.DecisionType,
	ctx map[string]any,
	options []string,
	autoResolve bool,
) *schemas.Decision {
	// audit L8 (2026-11-05): nil guard — step is required (dereferenced below).
	if graph == nil || step == nil {
		return nil
	}
	// Inject available models for dynamic escalation (MADMDE)
	if ctx == nil {
		ctx = make(map[string]any)
	}
	if s.registry != nil {
		ctx["available_models"] = s.registry.GetHealthyModelsSummary()
	}
	// Resume-at-cap: annotate the decision context so interactive operators
	// and auto-resolvers can see that resume_more_turns would be a no-op.
	if dtype == schemas.DecisionMaxTurnsExhausted {
		chunk := 50
		if s.registry != nil && s.registry.System.MaxToolTurns > 0 {
			chunk = s.registry.System.MaxToolTurns
		}
		ctx["bonus_at_cap"] = step.TurnsBudgetBonus >= chunk*4
	}
	// [CORE: DAG Surgery Option Injection] (2026-09-07)
	// When the decision type is upstream_insufficient or step_failed with
	// context_deficit, add "rewrite_dag" as a valid option for the external
	// decider (or E5 NonInteractive auto-resolver) to choose.
	if dtype == schemas.DecisionUpstreamInsufficient {
		options = append(options, "rewrite_dag")
	} else if dtype == schemas.DecisionStepFailed {
		rootCause, _ := ctx["root_cause"].(string)
		if rootCause == "context_deficit" || rootCause == "capability_required" {
			options = append(options, "rewrite_dag")
		}
	}

	// Skip cascade guard + scenario-aware filtering: remove "skip" from
	// options when (1) consecutive skips have reached the limit, or
	// (2) root_cause indicates downstream steps will just fail too.
	maxSkips := 3
	if s.registry != nil && s.registry.System.MaxConsecutiveSkips > 0 {
		maxSkips = s.registry.System.MaxConsecutiveSkips
	}
	s.Mu.RLock()
	consecutiveSkips := graph.ConsecutiveSkips
	// Decider global view (2026-10-23): the decider must be able to see the
	// products in the task's space before choosing. Snapshot under the lock
	// (these are walker-mutated). Lists/pointers only — full payloads stay
	// fetchable via get_step_result / the artifact paths, so a decision is not
	// bloated with workspace values.
	var outputFiles []schemas.OutputFile
	if len(graph.OutputFiles) > 0 {
		outputFiles = append(outputFiles, graph.OutputFiles...)
	}
	var artifacts []schemas.ArtifactContract
	if len(graph.Artifacts) > 0 {
		artifacts = append(artifacts, graph.Artifacts...)
	}
	var workspaceKeys []string
	for k := range graph.GlobalWorkspace {
		workspaceKeys = append(workspaceKeys, k)
	}
	resultRef := step.ResultRef
	s.Mu.RUnlock()
	options = filterOptionsForTier(consecutiveSkips, maxSkips, ctx, options, graph != nil && graph.SubmitterIsAdmin)

	if resultRef != "" {
		ctx["result_ref"] = resultRef
	}
	if len(outputFiles) > 0 {
		ctx["output_files"] = outputFiles
	}
	if len(artifacts) > 0 {
		ctx["artifacts"] = artifacts
	}
	if len(workspaceKeys) > 0 {
		slices.Sort(workspaceKeys)
		ctx["workspace_keys"] = workspaceKeys
	}

	dec := &schemas.Decision{
		ID:      schemas.NewDecisionID(),
		StepID:  step.ID,
		Type:    dtype,
		Context: ctx,
		Options: options,
		Created: time.Now(),
	}

	// Infer Kind from context: if response_schema is present, this is a
	// structured-input (form) decision; otherwise default to choice.
	// See docs/plan/mcp-interaction-boundary-revision.md §6 v1.3.
	if rs, ok := ctx["response_schema"].(map[string]any); ok {
		dec.Kind = schemas.DecisionKindForm
		dec.ResponseSchema = rs
	} else {
		dec.Kind = schemas.DecisionKindChoice
	}

	// #15: Audit hash chain — record decision creation (tamper-evident).
	if s.auditLogger != nil {
		s.auditLogger.Log("addDecision", graph.TaskID, step.ID, dec.ID, string(dtype), "", options)
	}
	// NOTE: The former "Autonomous Decision Router" that auto-routed
	// generative_uncertainty → refine_and_retry was removed (2026-10-02).
	// It called SubmitDecision BEFORE the decision was enqueued, so the
	// call always failed silently, and the early return prevented the
	// decision from being added to PendingDecisions — causing silent
	// deadlocks. The E5 NonInteractive auto-resolution below replaces it.
	// Race fix: protect graph.Status and graph.PendingDecisions with Mu.
	// Must unlock before broadcastDone (line 87) which takes Mu.Lock —
	// sync.RWMutex is not reentrant.
	s.Mu.Lock()
	// P0 fix (2026-10-03, eval C6): Guard against terminal states.
	// If the graph was cancelled or failed while this decision was being
	// prepared, do not transition it back to blocked — that would silently
	// lose the cancellation/failure. TestDelegationMode_CancelTask relies on this.
	if isTerminalStatus(graph.Status) {
		s.Mu.Unlock()
		return nil
	}
	if dtype != schemas.DecisionHumanApprovalRequired {
		if failureClass, _ := ctx["failure_class"].(string); failureClass != "" {
			graph.FailureClass = failureClass
		} else if dtype == schemas.DecisionStepFailed {
			if rootCause, _ := ctx["root_cause"].(string); rootCause != "" {
				graph.FailureClass = rootCause
			}
		}
		if rootCause, _ := ctx["root_cause"].(string); rootCause != "" {
			graph.RootCause = rootCause
		}
	}
	graph.PendingDecisions = append(graph.PendingDecisions, dec)
	// Step-level blocking: the step is already StepFailed/StepBlocked by
	// maybeBlock/handleDefaultFailure. We do NOT set graph.Status = GraphBlocked
	// here — that would stall independent parallel branches. The graph stays
	// GraphRunning; ReadySteps() naturally excludes blocked steps.
	s.Mu.Unlock()

	// Persist the decision state immediately to prevent restart loops
	s.persistGraph(graph)

	// Notify WaitTask callers that the graph state changed (pending decision
	// available). WaitTask's fast path checks len(PendingDecisions) > 0.
	s.broadcastDone(graph.TaskID)

	s.publishDecisionEvent(graph, step, dec, dtype, ctx, options)

	// E5 fix (2026-10-02): NonInteractive auto-resolution. The full strategy
	// and risk-tier rationale lives on maybeAutoResolveNonInteractive, which
	// this call defers to. MRTR input decisions deliberately skip it: a
	// synchronous tool goroutine is waiting on this exact decision ID.
	if autoResolve {
		s.maybeAutoResolveNonInteractive(graph, step, dec, dtype, ctx, options)
	}
	return dec
}

// publishDecisionEvent emits the DecisionRequired log + event with the D7
// prompt/workspace payload and confirmation descriptor. Extracted from
// addDecision for size ratchet compliance.
func (s *DirectedEngine) publishDecisionEvent(graph *schemas.TaskGraph, step *schemas.Step, dec *schemas.Decision, dtype schemas.DecisionType, ctx map[string]any, options []string) {
	s.logger.Log(obs.EventDecisionRequired, graph.TaskID, step.ID, map[string]any{
		"decision_id": dec.ID,
		"type":        dtype,
		"options":     options,
	})
	// D7 fix (DELEGATION_HANDOVER_REDESIGN.md §4.7): include prompt (truncated
	// to 8KB) and workspace in the event payload so webhook receivers know
	// WHAT to execute, not just THAT a decision exists.
	eventPayload := map[string]any{
		"decision_id": dec.ID,
		"type":        string(dtype),
		"options":     options,
	}
	if prompt, ok := ctx["prompt"]; ok {
		if promptMap, ok := prompt.(map[string]any); ok {
			// D7 §10.2: truncate field values before marshaling, not marshaled
			// bytes, to avoid severing UTF-8 or cutting mid-JSON.
			eventPayload["prompt"] = truncatePromptForEvent(promptMap, 8192)
			if ws, ok := promptMap["workspace"]; ok {
				eventPayload["workspace"] = ws
			}
		}
	}
	// Confirmation gate: include the confirmation descriptor in the event
	// payload so the frontend can render an ApprovalCard. See
	// docs/plan/mcp-confirmation-ui-design.md §3 L0.
	if conf, ok := ctx["confirmation"]; ok {
		eventPayload["confirmation"] = conf
	}
	s.publishEvent(graph.TaskID, step.ID, obs.EventDecisionRequired, eventPayload)
}

// maybeAutoResolveNonInteractive implements E5: in unattended mode (CI / batch
// eval), a decision that would block forever is auto-resolved, using the SAME
// SubmitDecision path an external caller uses (reuses pending-removal + run()
// restart). Runs in a goroutine so the current step goroutine can unwind first —
// SubmitDecision cancels the run ctx, which would otherwise abort this step
// mid-flight. Config-gated; default off.
//
// Two strategies:
//   - delegate    — DecisionDeciderRole is set: spawn that role to evaluate
//     the decision context and choose. Falls back to conservative
//     if the decider errors or returns an invalid choice.
//   - conservative — no decider role: use defaultNonInteractiveChoice (hardcoded
//     safe defaults). Guaranteed to terminate.
//
// #14 (ADDED 2026-10-10): RiskTier-based rate limiting.
//   - RiskTierCritical (browser/payment/deploy) → never auto-resolve.
//   - Non-critical → 30s rate limit per step; if same step had a decision
//     within 30s, skip auto-resolution (let maxTurns exhaust naturally).
//
// See docs/completed/2026-10-26/STEP_PLAN_MODE_DESIGN.md §13.3.
func (s *DirectedEngine) maybeAutoResolveNonInteractive(graph *schemas.TaskGraph, step *schemas.Step, dec *schemas.Decision, dtype schemas.DecisionType, ctx map[string]any, options []string) {
	if s.registry == nil || !s.registry.System.NonInteractive {
		return
	}
	// #14: Critical tier never auto-resolves — unless explicitly overridden.
	tier, _ := schemas.DetermineRiskTier(step.Task, step.AdditionalMCPs)
	if tier == schemas.RiskTierCritical && !s.registry.System.AllowCriticalAutoResolve {
		s.logger.Log(obs.EventDecisionAutoResolved, graph.TaskID, step.ID, map[string]any{
			"decision_id": dec.ID,
			"skipped":     "risk_tier_critical",
		})
		return
	}
	if tier == schemas.RiskTierCritical {
		// Override is on — proceeding despite critical tier.
		s.logger.Log(obs.EventDecisionAutoResolved, graph.TaskID, step.ID, map[string]any{
			"decision_id": dec.ID,
			"override":    "allow_critical_auto_resolve",
			"tier":        string(tier),
		})
	}

	// #14: Rate limit non-critical decisions — 30s per step.
	s.recentDecisionsMu.Lock()
	if s.recentDecisions[graph.TaskID] == nil {
		s.recentDecisions[graph.TaskID] = make(map[string]time.Time)
	}
	if last, ok := s.recentDecisions[graph.TaskID][step.ID]; ok && time.Since(last) < 30*time.Second {
		s.recentDecisionsMu.Unlock()
		s.logger.Log(obs.EventDecisionAutoResolved, graph.TaskID, step.ID, map[string]any{
			"decision_id": dec.ID,
			"skipped":     "rate_limited",
		})
		return
	}
	s.recentDecisions[graph.TaskID][step.ID] = time.Now()
	s.recentDecisionsMu.Unlock()
	taskID, decID := graph.TaskID, dec.ID
	// Resume-at-cap guard: when TurnsBudgetBonus is already at the chunk*4
	// cap, resume_more_turns is a no-op (add+clamp = net zero). Filter it
	// from the options so the auto-resolver picks a productive alternative
	// (escalate_model / refine_and_retry / abort) instead of looping forever.
	if dtype == schemas.DecisionMaxTurnsExhausted {
		chunk := 50
		if s.registry != nil && s.registry.System.MaxToolTurns > 0 {
			chunk = s.registry.System.MaxToolTurns
		}
		if step.TurnsBudgetBonus >= chunk*4 {
			filtered := make([]string, 0, len(options))
			for _, o := range options {
				if o != "resume_more_turns" {
					filtered = append(filtered, o)
				}
			}
			options = filtered
		}
	}
	// Captured OUTSIDE the goroutine: the decider must run as the tier of the
	// task that owns the decision. Reading graph.SubmitterIsAdmin inside the
	// closure would let a later mutation change it mid-flight, and the whole
	// point of this value is that the decider is an INTERNAL sub-spawn of
	// this task — not a fresh public caller (2026-10-26 root cause).
	deciderSubmitterIsAdmin := graph.SubmitterIsAdmin
	deciderOwnerID := graph.OwnerID // inherit, do not default (2026-10-27 OAUTH §8.1)
	deciderRole := s.registry.System.DecisionDeciderRole
	s.logger.Log(obs.EventDecisionAutoResolved, taskID, step.ID, map[string]any{
		"decision_id":  decID,
		"type":         string(dtype),
		"options":      options,
		"decider_role": deciderRole,
	})
	s.goBackground(func() {
		// audit NEW-P1: bound concurrent decision-resolution goroutines
		// to prevent unbounded LLM HTTP calls when many steps block in
		// parallel. Non-blocking send — if semaphore is full, skip (the
		// decision will be resolved on the next addDecision call or by
		// a human). This mirrors the crystSem pattern in reflection.go.
		select {
		case s.decSem <- struct{}{}:
			defer func() { <-s.decSem }()
		default:
			return // semaphore full; skip this resolution attempt
		}
		choice, payload := s.resolveNonInteractiveDecision(deciderRole, taskID, decID, step.ID, dtype, ctx, options, deciderSubmitterIsAdmin, deciderOwnerID, dec.Kind, dec.ResponseSchema)
		if choice == "" {
			return // must not auto-resolve (e.g. human_approval_required)
		}
		if payload != "" {
			if err := s.SubmitDecisionWithPayload(taskID, decID, choice, payload); err != nil {
				s.logger.Log(obs.EventDecisionAutoResolved, taskID, step.ID, map[string]any{
					"decision_id":        decID,
					"auto_resolve_error": err.Error(),
				})
			}
		} else {
			if err := s.SubmitDecision(taskID, decID, choice); err != nil {
				s.logger.Log(obs.EventDecisionAutoResolved, taskID, step.ID, map[string]any{
					"decision_id":        decID,
					"auto_resolve_error": err.Error(),
				})
			}
		}
	})
}

// logDecisionAwaitingHuman records that unattended mode has no safe automatic
// answer for this decision and is deliberately waiting for a human. Without it
// the only symptom is a 24h stale timeout that reads like an unexplained hang.
func (s *DirectedEngine) logDecisionAwaitingHuman(taskID, stepID, decID string, dtype schemas.DecisionType, reason string) {
	s.logger.Log(obs.EventDecisionAwaitingHuman, taskID, stepID, map[string]any{
		"decision_id":   decID,
		"decision_type": string(dtype),
		"reason":        reason,
	})
}

// resolveNonInteractiveDecision picks a choice for a blocked decision in
// unattended mode. Returns (choice, payload); choice="" means must not
// auto-resolve. For kind=choice, payload is always "". For kind=form|
// free_text|edit, payload carries the structured response.
//
// Kind dispatch (v1.3, docs/plan/mcp-interaction-boundary-revision.md §6):
//   - kind=choice: System One → decider → conservative (byte-identical to pre-v1.3)
//   - kind=form|free_text|edit: skip System One (it produces no free text),
//     decider generates structured JSON per ResponseSchema, fail-fast on
//     no decider / generation failure / schema violation.
func (s *DirectedEngine) resolveNonInteractiveDecision(
	deciderRole, taskID, decID, stepID string,
	dtype schemas.DecisionType,
	ctx map[string]any,
	options []string,
	submitterIsAdmin bool,
	ownerID string,
	kind schemas.DecisionKind,
	responseSchema map[string]any,
) (string, string) {
	// human_approval_required: legal/compliance gate. Must not auto-resolve
	// unless explicitly overridden via AllowHumanApprovalAutoResolve.
	if dtype == schemas.DecisionHumanApprovalRequired &&
		s.registry != nil && !s.registry.System.AllowHumanApprovalAutoResolve {
		s.logDecisionAwaitingHuman(taskID, stepID, decID, dtype, "human_approval_gate")
		return "", "" // must wait for a human
	}

	// auth_required: no unattended path exists. A login is a human act and a
	// credential is never something the engine may invent, so neither a decider
	// nor a retry can make progress; waiting for the 24h stale timeout would
	// turn the trust delegation into a hang. Fail fast with abort.
	// See docs/plan/skill-cli-credential-design.md §9 acceptance 1.
	if dtype == schemas.DecisionAuthRequired {
		for _, o := range options {
			if o == "abort" {
				s.logger.Log(obs.EventDecisionAutoResolved, taskID, stepID, map[string]any{
					"decision_id": decID,
					"fallback":    "auth_required_unattended",
				})
				if s.auditLogger != nil {
					s.auditLogger.Log("autoResolve", taskID, stepID, decID, string(dtype), "abort", options)
				}
				return "abort", ""
			}
		}
		return "", "" // no abort offered: wait for a human rather than invent one
	}
	// Non-choice kinds: skip System One (Text:"" produces no free text),
	// use decider with ResponseSchema, fail-fast if no decider.
	if kind != schemas.DecisionKindChoice && kind != "" {
		if deciderRole == "" || s.spawner == nil {
			// Fail-fast: no decider configured for structured input.
			// Fall back to conservative default (skip/abort) rather than
			// silently hanging for 24h until stale timeout.
			s.logger.Log(obs.EventDecisionAutoResolved, taskID, stepID, map[string]any{
				"decision_id": decID,
				"fallback":    "no_decider_for_structured_input",
				"kind":        string(kind),
			})
			choice, ok := defaultNonInteractiveChoice(dtype, options)
			if !ok {
				s.logDecisionAwaitingHuman(taskID, stepID, decID, dtype, "no_conservative_default")
				return "", ""
			}
			if s.auditLogger != nil {
				s.auditLogger.Log("autoResolve", taskID, stepID, decID, string(dtype), choice, options)
			}
			return choice, ""
		}
		observability.GetGlobalMetrics().Inc("orchestrator.decision_gate.calls", 1)
		choice, payload, ok := s.spawnStructuredDecider(deciderRole, taskID, stepID, dtype, ctx, options, responseSchema, submitterIsAdmin, ownerID)
		if !ok {
			// Decider failed or schema violation — fail-fast to conservative.
			s.logger.Log(obs.EventDecisionAutoResolved, taskID, stepID, map[string]any{
				"decision_id": decID,
				"fallback":    "structured_decider_failed",
				"kind":        string(kind),
			})
			choice, ok := defaultNonInteractiveChoice(dtype, options)
			if !ok {
				s.logDecisionAwaitingHuman(taskID, stepID, decID, dtype, "structured_decider_failed_no_default")
				return "", ""
			}
			if s.auditLogger != nil {
				s.auditLogger.Log("autoResolve", taskID, stepID, decID, string(dtype), choice, options)
			}
			return choice, ""
		}
		if s.auditLogger != nil {
			s.auditLogger.Log("autoResolve", taskID, stepID, decID, string(dtype), choice, options)
		}
		return choice, payload
	}

	// kind=choice (default): original strategy chain, byte-identical.
	// System One strategy: fast probability-based pick (38.8ms vs 2-5s LLM).
	if s.systemOneProvider != nil && s.systemOneCfg.EnableDecisionGate {
		if choice, _, ok := s.askSystemOneForDecision(taskID, decID, stepID, dtype, ctx, options); ok {
			return choice, ""
		}
		s.logger.Log(obs.EventDecisionAutoResolved, taskID, stepID, map[string]any{
			"decision_id": decID,
			"fallback":    "systemone_failed_or_low_confidence",
		})
	}
	// Delegate strategy: spawn decider role to choose.
	if deciderRole != "" && s.spawner != nil {
		observability.GetGlobalMetrics().Inc("orchestrator.decision_gate.calls", 1)
		if choice, ok := s.spawnDecider(deciderRole, taskID, stepID, dtype, ctx, options, submitterIsAdmin, ownerID); ok {
			return choice, ""
		}
		// Decider failed or returned invalid choice — fall through to conservative.
		s.logger.Log(obs.EventDecisionAutoResolved, taskID, stepID, map[string]any{
			"decision_id": decID,
			"fallback":    "decider_failed_or_invalid",
		})
	}
	// Conservative strategy: hardcoded safe defaults.
	choice, ok := defaultNonInteractiveChoice(dtype, options)
	if !ok {
		s.logDecisionAwaitingHuman(taskID, stepID, decID, dtype, "no_conservative_default")
		return "", ""
	}
	// #15: Audit hash chain — record auto-resolution (tamper-evident).
	if s.auditLogger != nil {
		s.auditLogger.Log("autoResolve", taskID, stepID, decID, string(dtype), choice, options)
	}
	return choice, ""
}

// spawnDecider, spawnStructuredDecider, extractJSON, containsWord, isWordChar
// and askSystemOneForDecision moved to scheduler_decision_deciders.go
// (file size ratchet).

// Tier/option policy (publicTierOptions, PublicTierAllowsChoice,
// filterPublicOptions, filterOptionsForTier, filterSkipOptions,
// defaultNonInteractiveChoice) lives in scheduler_decision_tiers.go.

// RequestAutonomousAbort lets the Main Agent request a structured task abort
// (cost governance, dead-loop detection, etc.). It does NOT cancel the task —
// it creates a human-in-the-loop decision. The user confirms or rejects.
//
// Design ref: docs/completed/2026-09-14/COST_GOVERNANCE_ACTIVE_ALERT_AND_CONTROL.md §3.3-3.4.
// Main Agent has recommendation power; user has approval power.
func (s *DirectedEngine) RequestAutonomousAbort(taskID, stepID string, failureClass FailureClass, reason string) {
	s.Mu.RLock()
	graph := s.graphs[taskID]
	if graph == nil {
		s.Mu.RUnlock()
		return
	}
	step := graph.Steps[stepID] // audit C-4: map read must be under RLock (MutateGraphTopology can add steps)
	s.Mu.RUnlock()
	if step == nil {
		return
	}

	// P1-7 (2026-10-10): Path B — before aborting, attempt to re-plan with
	// the task_planner role. If the planner produces a new plan, the abort
	// decision includes it as a "replan" option.
	// See docs/completed/CONTEXT_ARCHIVE_TOPIC_SEGMENTATION_DESIGN.md §3.2.
	replanResult := s.tryPlannerReplan(taskID, stepID, reason, graph.SubmitterIsAdmin, graph.OwnerID)

	decisionCtx := map[string]any{
		"failure_class": string(failureClass),
		"reason":        reason,
		"requested_by":  "main_agent",
	}
	options := []string{"confirm_abort", "continue"}
	if replanResult != "" {
		decisionCtx["planner_replan"] = replanResult
		options = append([]string{"replan"}, options...)
	}
	s.addDecision(graph, step, schemas.DecisionAutonomousAbortRequested, decisionCtx, options)
}

// tryPlannerReplan attempts to spawn the task_planner role to re-plan the DAG
// when the main agent is blocked or requests an abort. Returns the planner's
// output (a markdown plan) or empty string if planning fails or is not configured.
//
// Path B (Planner Role): uses SearchAllStepSummaries to get full task history.
// See docs/completed/CONTEXT_ARCHIVE_TOPIC_SEGMENTATION_DESIGN.md §3.2.
func (s *DirectedEngine) tryPlannerReplan(taskID, stepID, reason string, submitterIsAdmin bool, ownerID string) string {
	// Check if task_planner role exists in registry.
	if s.registry == nil {
		return ""
	}
	s.registry.Mu.RLock()
	_, plannerExists := s.registry.Roles["task_planner"]
	s.registry.Mu.RUnlock()
	if !plannerExists {
		return ""
	}

	// Build context: task graph + archive step summaries.
	// T4 fix (2026-10-19): extract ALL needed values under the lock —
	// graph.Steps is a map (concurrent read+write = panic), graph.Status
	// and len(graph.Steps) are data races if read after RUnlock.
	s.Mu.RLock()
	graph := s.graphs[taskID]
	var roleHint string
	var graphStatus string
	var stepCount int
	if graph != nil {
		graphStatus = string(graph.Status)
		stepCount = len(graph.Steps)
		if st := graph.Steps[stepID]; st != nil {
			roleHint = st.RoleID
		}
	}
	s.Mu.RUnlock()
	if graph == nil {
		return ""
	}

	// Query Archive for all step summaries in this task (Path B).
	var summariesText string
	if s.Archive != nil {
		summaries := s.Archive.SearchAllStepSummaries(taskID, s.ProjectOf(taskID), reason, 10)
		if len(summaries) > 0 {
			var sb strings.Builder
			sb.WriteString("\n\n## Completed Step Summaries\n")
			for _, sm := range summaries {
				stepLabel := sm.NodeID
				if stepLabel == "" && len(sm.StepIDs) > 0 {
					stepLabel = sm.StepIDs[0]
				}
				if stepLabel == "" {
					stepLabel = "unknown"
				}
				sb.WriteString(fmt.Sprintf("- **Step %s**: %s\n", stepLabel, sm.Summary))
			}
			summariesText = sb.String()
		}
	}

	// Build planning prompt.
	//
	// 2026-10-18: the prompt previously ended with "Output your revised plan
	// as markdown", contradicting the task_planner role instruction (which
	// demands a JSON task graph) and the only consumer of this value
	// (submitDecision's "replan" option, which needs steps to inject).
	// The contract below is now JSON, and the catalog is supplied so the
	// planner can name real tools instead of guessing.
	// T4 fix (2026-10-19): roleHint, graphStatus, stepCount extracted under
	// s.Mu.RLock above — no more lock-after-unlock reads on graph.Steps/Status.
	toolCatalog, _ := s.plannerToolCatalog(roleHint, graph.SubmitterIsAdmin)
	roleList, _ := s.plannerAllowedRoles()

	prompt := fmt.Sprintf(`You are a Task Planner. The current execution has hit a problem and needs re-planning.

Task ID: %s
Problem Step: %s
Reason for re-plan: %s

Current DAG status: %s
Steps: %d

Analyze the situation and produce a revised execution plan. Consider what has already been done and what needs to change.%s
%s
%s
%s

Note: the problem step will be marked deprecated and replaced by the steps you emit.`,
		taskID, stepID, reason, graphStatus, stepCount, summariesText,
		roleList, toolCatalog, planJSONContract)

	// Spawn the planner role.
	//
	// Timeout is configurable: a 60s hard limit was too tight for a planner
	// that must read a large tool catalog on a slow endpoint.
	timeoutSecs := 90
	if s.registry != nil {
		s.registry.Mu.RLock()
		if v := s.registry.System.PlannerTimeoutSecs; v > 0 {
			timeoutSecs = v
		}
		s.registry.Mu.RUnlock()
	}
	plannerCtx, cancel := context.WithTimeout(s.lifecycleCtx, time.Duration(timeoutSecs)*time.Second)
	defer cancel()

	res, err := s.spawner.Spawn(plannerCtx, &SpawnRequest{
		TaskID:      taskID,
		StepID:      stepID + "_planner",
		RoleID:      "task_planner",
		Task:        prompt,
		RoutingMode: schemas.RoutingModeLegacy,
		// Inherit the aborting task's tier — see spawnDecider for why (2026-10-26).
		SubmitterIsAdmin: submitterIsAdmin,
		OwnerID:          ownerID, // inherit owning graph's owner (2026-10-27 OAUTH §8.1)
	})
	if err != nil || res == nil {
		return ""
	}

	raw := plannerResultText(res)
	if raw == "" {
		return ""
	}

	// Validate now, at decision-creation time, so a broken plan never
	// reaches submitDecision as a "replan" option that would silently do
	// nothing. A rejected plan is logged with the reason and the option is
	// simply not offered.
	steps, perr := s.parsePlannerOutput(raw, roleHint, graph.SubmitterIsAdmin)
	if perr != nil {
		s.logger.Log("planner_replan_rejected", taskID, stepID, map[string]any{
			"reason": perr.Error(),
			"raw":    truncateForLog(raw, 2000),
		})
		return ""
	}
	if len(steps) == 0 {
		return ""
	}

	payload, merr := json.Marshal(map[string]any{"replacement_steps": steps})
	if merr != nil {
		return ""
	}
	return string(payload)
}
