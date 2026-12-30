package core

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/daybeam/vortex/config"
	"github.com/daybeam/vortex/core/obs"
	"github.com/daybeam/vortex/pkg/observability"
	"github.com/daybeam/vortex/schemas"
)

func (s *DirectedEngine) validateTaskComplexity(inputs []schemas.StepInput) error {
	if len(inputs) == 0 {
		return errors.New("steps is required")
	}

	// RejectSimpleTasks gate (opt-in, ADDED 2026-10-20): when the flag is off
	// (the default), single-step local tasks are accepted so they can reach
	// the Smart Routing Fast-Path below, which already handles them with
	// near-zero overhead (minimal graph entry + Spawn, no DAG/manifest/run
	// loop). Only opt into the rejection for local (llama.cpp/vLLM)
	// deployments that want to prevent orchestrator misuse as a plain shell.
	if !s.rejectSimpleTasksEnabled() {
		return nil
	}

	// Rule: Reject tasks that are just a single "local" step with no specialized skills.
	// These are high-overhead and should be done directly by the caller.
	if len(inputs) == 1 {
		inp := inputs[0]
		s.registry.Mu.RLock()
		role := s.registry.Roles[inp.RoleID]
		s.registry.Mu.RUnlock()

		isLocal := false
		if role != nil && role.Provider == "local" {
			isLocal = true
		} else if role == nil && s.registry.DefaultProvider == "local" {
			// Fallback if role is not yet created (dynamic generation)
			isLocal = true
		}

		if isLocal && len(inp.AdditionalSkills) == 0 && len(inp.AdditionalMCPs) == 0 {
			return fmt.Errorf("REJECTED: Task %q is too simple for orchestration. "+
				"Single-step local tasks incur unnecessary scheduling overhead. "+
				"Please execute this task directly using your local tools.", inp.Task)
		}
	}

	return nil
}

// validateWorkspaceKeyCollisions checks for parallel steps that both use
// "overlay" merge strategy on the same TargetKey. Such steps produce
// non-deterministic results (last writer wins) because parallel steps
// execute in arbitrary order. Logs a warning; does not reject the task.
//
// Zone 2 boundary fix (C10): two steps are "parallel" if neither directly
// depends on the other. This is a conservative check — it may flag steps
// that are transitively ordered, but over-warning is safer than missing a
// real collision.
func (s *DirectedEngine) validateWorkspaceKeyCollisions(steps map[string]*schemas.Step) {
	// Build TargetKey → overlay step IDs index.
	overlayByKey := make(map[string][]string)
	for _, step := range steps {
		if step.MergeStrategy == "overlay" && step.TargetKey != "" {
			overlayByKey[step.TargetKey] = append(overlayByKey[step.TargetKey], step.ID)
		}
	}

	for key, stepIDs := range overlayByKey {
		if len(stepIDs) < 2 {
			continue
		}
		// Check each pair for direct dependency.
		for i := 0; i < len(stepIDs); i++ {
			for j := i + 1; j < len(stepIDs); j++ {
				a, b := stepIDs[i], stepIDs[j]
				aDependsOnB := sliceContains(steps[a].DependsOn, b)
				bDependsOnA := sliceContains(steps[b].DependsOn, a)
				if !aDependsOnB && !bDependsOnA {
					s.logger.Log("EventWorkspaceKeyCollision", "", "", map[string]any{
						"target_key": key,
						"step_a":     a,
						"step_b":     b,
						"warning":    "parallel overlay on same TargetKey — non-deterministic result",
					})
				}
			}
		}
	}
}

// sliceContains is a simple slice membership check for string slices.
func sliceContains(slice []string, item string) bool {
	for _, s := range slice {
		if s == item {
			return true
		}
	}
	return false
}

func (s *DirectedEngine) Submit(inputs []schemas.StepInput) (string, error) {
	return s.SubmitWithSessionIR(inputs, nil, nil, nil, "", "", "", 0, 0, "")
}

func (s *DirectedEngine) SubmitOwned(inputs []schemas.StepInput, ownerID string) (string, error) {
	return s.SubmitWithSessionIR(inputs, nil, nil, nil, "", "", "", 0, 0, ownerID)
}

func firstScheduleDelivery(inputs []schemas.StepInput) *schemas.ScheduleDelivery {
	for i := range inputs {
		if inputs[i].Delivery != nil {
			return inputs[i].Delivery
		}
	}
	return nil
}

// SubmitWithSession is a convenience wrapper that propagates sessionID to the
// task graph so the WireTaskCompletionCallbacks callback can find the chat
// session and notify it when the task completes. Without this, delegated tasks
// have graph.SessionID="" and the completion callback silently returns.
func (s *DirectedEngine) SubmitWithSession(inputs []schemas.StepInput, sessionID string) (string, error) {
	return s.SubmitWithSessionIR(inputs, nil, nil, nil, "", sessionID, "", 0, 0, "")
}

// SubmitWithWorkspace is SubmitWithSession plus the workspace root.
//
// SubmitWithSession hardcodes workspaceRoot="" — right for MCP callers that
// never had one, wrong for the chat gateway, which *does* know the workspace
// (ChatHarness.SessionRoot, sourced from HARNESSBENCH_WORKSPACE) but used to
// drop it at this exact call. The consequence was not an error anywhere: the
// graph got WorkspaceRoot="", scheduler_dag_exec passed that to SpawnRequest,
// and every step agent's core tools resolved against outputs/<taskID> — a
// directory containing only manifest.json. The delegated agent could still
// write files ("it worked"), it just wrote them where nobody would look and
// could not read the documents it was asked to analyse.
//
// harness-bench D3, 2026-10-30. See T2-STALL-RESUME-2026-10-30.md §12.7.
func (s *DirectedEngine) SubmitWithWorkspace(inputs []schemas.StepInput, sessionID, workspaceRoot string) (string, error) {
	return s.SubmitWithSessionIR(inputs, nil, nil, nil, "", sessionID, workspaceRoot, 0, 0, "")
}

func (s *DirectedEngine) SubmitWithSessionIR(inputs []schemas.StepInput, roles []*config.Role, skills []*config.Skill, providers []*config.ProviderConfig, mainProviderID string, sessionID string, workspaceRoot string, timeoutSecs int, tokenBudget int64, ownerID string) (taskID string, err error) {
	// C4: capture original inputs before any modification (expandSkills,
	// planner-first). The defer must store the caller's original input,
	// not planner-produced steps.
	originalInputs := make([]schemas.StepInput, len(inputs))
	copy(originalInputs, inputs)

	// C4: only store drafts for errors after validation passes. Security
	// rejections (workspace scope, guard violations) must not persist
	// potentially malicious content in memory.
	passedValidation := false

	// The closure is needed, not cosmetic: a deferred call evaluates its
	// arguments at defer time, so passing err directly would always pass nil.
	defer func() { s.saveDraftOnError(err, originalInputs, passedValidation) }()
	// ── Tier-Gated Workspace Scope: Complete Mediation (I3) ───────────
	// Defense-in-depth: even if the tools layer's ResolveWorkspaceRoot
	// was bypassed (e.g. direct API handler), the scheduler re-checks
	// that workspaceRoot is within the allowed scope for the owner.
	// See docs/completed/2026-10-21/TIER_GATED_WORKSPACE_SCOPE_DESIGN.md §3.5.
	if err := s.validateWorkspaceScope(workspaceRoot, ownerID); err != nil {
		return "", fmt.Errorf("workspace scope violation: %w", err)
	}

	// ── Session-to-Workspace Binding (D1) ───────────────────────────────
	// Validate workspaceRoot against the AllowedWorkspaces whitelist before
	// accepting any work. Nil-safe: when s.Sessions is nil (tests, backward
	// compat), the check is skipped. When sessionID/workspaceRoot are empty
	// (legacy Submit() path), the check is also skipped.
	if s.Sessions != nil && sessionID != "" && workspaceRoot != "" {
		if _, err := s.Sessions.CreateOrBind(sessionID, workspaceRoot); err != nil {
			return "", fmt.Errorf("session-workspace binding rejected: %w", err)
		}
	}
	// ────────────────────────────────────────────────────────────────────

	// ── Smart Runtime Guardrail (Input Guard) ────────────────────────
	if err := EvaluateAndGuardInputs(inputs, s.registry); err != nil {
		s.logger.Log("GuardViolationIntercepted", "", "", map[string]any{"error": err.Error()})
		return "", err
	}
	// ────────────────────────────────────────────────────────────────

	// ── Pre-check: submission validity (complexity + role callability) ─
	if err := s.validateSubmission(inputs); err != nil {
		return "", err
	}

	// C4: all validation/security checks passed. Drafts may now be saved
	// for downstream errors (but not for the security rejections above).
	passedValidation = true

	// ── Directory-Skill Expansion (PRD §2.2, Skill Interpreter) ──────
	// If the first input targets a role bound to a DirectorySkill, expand
	// it into a multi-step DAG. No-op when no DirectorySkill is bound.
	expandInputs, expandErr := s.expandSkillsIfNecessary(inputs, roles, skills)
	if expandErr != nil {
		return "", expandErr
	}
	inputs = expandInputs
	// ────────────────────────────────────────────────────────────────

	// Planner-first is opt-in, budgeted and best-effort for one dependency-free
	// step. Multi-step submissions already carry the caller's DAG design.
	// See docs/architecture/ARCHITECTURE_FLOWS.md §4.
	if len(inputs) == 1 && len(inputs[0].DependsOn) == 0 && s.plannerFirstEnabled() {
		probeTask := inputs[0].Task
		planTaskID := schemas.NewTaskID()
		planned, reason := s.RequestPlanning(planTaskID, inputs[0].RoleID, probeTask, 0, inputs[0].SubmitterIsAdmin, ownerID, sessionID)
		if reason != "" {
			s.logger.Log("planner_first_skipped", planTaskID, inputs[0].ID, map[string]any{
				"reason": reason,
			})
		}
		if len(planned) > 0 {
			// The planner owns the DAG now. Preserve the caller's
			// per-run settings that are not part of a plan (skills,
			// context refs, deliver contract, verifier config) onto
			// the terminal steps, otherwise the plan would silently
			// drop them.
			inheritCallerSettings(planned, inputs[0])
			// 🔴 A one-step plan buys nothing structural. It is the same
			// single step with no dependency, so there is no parallelism and
			// no context isolation — the two things a plan exists to buy.
			// Its ONLY delta is replacing the caller's task text, and that
			// replacement is measurably lossy: rewriting "payment requests
			// which have not been approved" as "fetch all payment requests,
			// then filter" moves a query argument into a post-processing
			// stage, so the executor drops the server-side filter and starts
			// scanning the unfiltered collection.
			//
			// Measured 4fab96f_3 (K=3, temperature 0, docs/54 §5.24): all
			// three trials were single_step, all three step texts said
			// "fetch all"; the executor paged 13 unfiltered pages with three
			// different page_limit values and never read payment_request
			// 1624 — 2-3/8, while the plain-ReAct arm read 7 filtered pages
			// and scored 8/8.
			//
			// So when the planner returns exactly the shape we already had,
			// keep the caller's task verbatim. The fast-path below is then
			// the plain ReAct loop it is supposed to be.
			if len(planned) == 1 && strings.TrimSpace(inputs[0].Task) != "" {
				planned[0].Task = inputs[0].Task
			}
			s.logger.Log("planner_first_applied", planTaskID, inputs[0].ID, map[string]any{
				"steps":     len(planned),
				"role":      inputs[0].RoleID,
				"task_kept": len(planned) == 1,
			})
			inputs = planned
		}
	}
	// ────────────────────────────────────────────────────────────────

	// Smart Routing Fast-Path: a single dependency-free step is not worth a DAG.
	// The whole mode lives in submitFastPath (kept next to this file); everything
	// below is the multi-step path.
	s.Mu.RLock()
	requireReview := s.registry.RequirePlanReview
	s.Mu.RUnlock()
	if fastPathTaskID, handled := s.submitFastPath(inputs, requireReview, sessionID, workspaceRoot, timeoutSecs, tokenBudget, ownerID); handled {
		return fastPathTaskID, nil
	}

	taskID = schemas.NewTaskID()
	traceID := observability.NewTraceID()
	steps := make(map[string]*schemas.Step, len(inputs))

	for _, inp := range inputs {
		maxRetries := inp.MaxRetries
		if maxRetries == 0 {
			maxRetries = 3
		}

		stepID := inp.ID
		if stepID == "" {
			stepID = fmt.Sprintf("step_%s", uuid.New().String()[:6])
		}

		step := &schemas.Step{
			ID:                       stepID,
			RoleID:                   inp.RoleID,
			Task:                     inp.Task,
			DependsOn:                inp.DependsOn,
			AdditionalSkills:         inp.AdditionalSkills,
			AdditionalMCPs:           inp.AdditionalMCPs,
			AdditionalToolAllowlists: inp.AdditionalToolAllowlists,
			ContextRefs:              inp.ContextRefs,
			FallbackFor:              inp.FallbackFor,
			Status:                   schemas.StepPending,
			MaxRetries:               maxRetries,
			ExitCriteria:             inp.ExitCriteria,
			DeterministicChecks:      inp.DeterministicChecks,
			VerifierModel:            inp.VerifierModel,
			RequireAudit:             inp.RequireAudit,
			MaxAutoRefine:            inp.MaxAutoRefine,
			EnableDebate:             inp.EnableDebate,
			MaxDebateRounds:          inp.MaxDebateRounds,
			EnableStepPlan:           inp.EnableStepPlan,
			OutputContract:           inp.OutputContract,
			Deliver:                  inp.Deliver, // ADDED 2026-08-30
			Delivery:                 inp.Delivery,
			MaxTurnsCap:              inp.MaxTurnsCap,
			ProviderOverride:         inp.ProviderOverride,
			LastWorkedOn:             time.Now(),
			GroupID:                  inp.GroupID,
			FailurePolicy:            inp.FailurePolicy,
			CompressionHint:          inp.CompressionHint,
			SpawnDepth:               inp.SpawnDepth,
			MaxSpawnDepth:            inp.MaxSpawnDepth,
			MaxLoopRounds:            inp.MaxLoopRounds,
			DynamicRubrics:           inp.DynamicRubrics,
			InputDir:                 inp.InputDir,
			MergeStrategy:            inp.MergeStrategy,
			TargetKey:                inp.TargetKey,
			InputMapping:             inp.InputMapping,
			Isolation:                inp.Isolation,
			ContextPolicy:            inp.ContextPolicy,
		}
		if step.AdditionalSkills == nil {
			step.AdditionalSkills = []string{}
		}
		if step.AdditionalMCPs == nil {
			step.AdditionalMCPs = []string{}
		}
		if step.ContextRefs == nil {
			step.ContextRefs = map[string]string{}
		}
		if step.AdditionalToolAllowlists == nil {
			step.AdditionalToolAllowlists = map[string][]string{}
		}
		steps[step.ID] = step
	}

	// Zone 2 boundary fix (C10): detect parallel steps with overlay + same TargetKey.
	s.validateWorkspaceKeyCollisions(steps)

	graph := &schemas.TaskGraph{
		TaskID:    taskID,
		TraceID:   traceID,
		ProjectID: resolveProjectID(inputs),
		Steps:     steps,
		Status:    schemas.GraphRunning, SubmitterIsAdmin: anySubmitterIsAdmin(inputs),
		PendingDecisions: []*schemas.Decision{},
		OutputFiles:      []schemas.OutputFile{},
		CreatedAt:        time.Now(),
		ContextTree:      make(map[string]*schemas.ContextNode),
		SessionRoles:     make(map[string]any),
		SessionSkills:    make(map[string]any),
		SessionProviders: make(map[string]any),
		MainProviderID:   mainProviderID,
		GlobalWorkspace:  make(map[string]any),
		SessionID:        sessionID,
		OwnerID:          ownerID,
		WorkspaceRoot:    workspaceRoot,
		Delivery:         firstScheduleDelivery(inputs),
		TimeoutSecs:      timeoutSecs,
		TokenBudget:      tokenBudget,
	}

	// Input Seeding: copy declared input directories into task workspace.
	// No-op when WorkspaceRoot is empty or no steps declare InputDir.
	if err := s.seedTaskInputs(graph, s.outputBase); err != nil {
		s.logger.Log("EventInputSeedError", graph.TaskID, "", map[string]any{"error": err.Error()})
	}

	// Initialize Token Budget (ADDED 2026-08-30)
	s.Mu.RLock()
	if s.registry != nil {
		graph.TokenBudget = s.registry.System.DefaultTaskTokenBudget
	}
	s.Mu.RUnlock()

	// Task-Local Closure: snapshot JIT tools referenced by any step so
	// TTL expiry mid-task doesn't cause "tool not found". See
	// docs/completed/2026-09-15/TASK_LOCAL_CLOSURE_AND_FALLBACK_DESIGN.md §2.1.
	if s.jit != nil {
		var allMCPs []string
		for _, inp := range inputs {
			allMCPs = append(allMCPs, inp.AdditionalMCPs...)
		}
		graph.LocalMCPs = s.jit.SnapshotJITTools(allMCPs)
	}

	applySessionAssets(graph, roles, skills, providers)
	s.resolveGraphVerifiers(graph)

	s.Mu.RLock()
	rr := s.registry.RequirePlanReview
	s.Mu.RUnlock()
	if rr {
		graph.Status = schemas.GraphPendingReview
	}

	// Initialize Root Node
	rootNode := &schemas.ContextNode{
		ID:     "root",
		Intent: "Initialization",
		Status: schemas.NodeActive,
	}
	if len(inputs) > 0 {
		rootNode.Intent = inputs[0].Task
		if len(rootNode.Intent) > 50 {
			rootNode.Intent = rootNode.Intent[:47] + "..."
		}
	}
	graph.ContextTree[rootNode.ID] = rootNode
	graph.CurrentNodeID = rootNode.ID

	// Async Embed root intent
	s.goBackground(func() { s.updateNodeEmbedding(taskID, rootNode.ID, rootNode.Intent) })

	s.Mu.Lock()
	s.graphs[taskID] = graph
	ctx, cancel := context.WithCancel(s.lifecycleCtx) // audit C2: derive from lifecycleCtx so Stop() cancels tasks
	s.cancelFuncs[taskID] = cancel
	s.doneChans[taskID] = make(chan struct{})
	s.Mu.Unlock()

	s.persistGraph(graph)
	s.pinBaseline(taskID, inputs)
	s.Broadcast()

	s.logger.Log(obs.EventTaskSubmitted, taskID, "", taskSubmittedDetail(len(steps), requireReview, graph))

	if !requireReview {
		// audit C1: startGraphExecutor handles UseSwarm branching.
		s.startGraphExecutor(ctx, taskID)
	}

	return taskID, nil
}

// saveDraftOnError persists the caller's ORIGINAL inputs (not the planner's
// steps) so a failed submission can be retried from the UI. Three guards are
// deliberate: nil drafts means drafts are off, empty inputs cannot produce a
// usable draft, and passedValidation=false means a security check rejected the
// submission: storing that content in memory is exactly what C4 forbids.
//
// It never sets taskID. A caller must check err before using the returned ID,
// and handing back a draft ID as a task ID would make a failed submission look
// like a queued task.
func (s *DirectedEngine) saveDraftOnError(err error, originalInputs []schemas.StepInput, passedValidation bool) {
	if err == nil || s.drafts == nil || len(originalInputs) == 0 || !passedValidation {
		return
	}
	steps := make([]any, len(originalInputs))
	for i, inp := range originalInputs {
		steps[i] = inp
	}
	s.drafts.Save(&TaskDraft{
		DraftID:    "draft_" + uuid.New().String()[:8],
		Steps:      steps,
		CreatedAt:  time.Now(),
		LastError:  err.Error(),
		FailedStep: -1,
	})
}
