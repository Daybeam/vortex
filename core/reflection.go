package core

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/daybeam/vortex/config"
	"github.com/daybeam/vortex/core/jit"
	"github.com/daybeam/vortex/core/obs"
	"github.com/daybeam/vortex/core/redact"
	"github.com/daybeam/vortex/pkg/env"
	"github.com/daybeam/vortex/providers"
	"github.com/daybeam/vortex/schemas"
	"github.com/daybeam/vortex/store"
)

// ReflectionEngine handles the synthesis of execution data into reusable experience.
type ReflectionEngine struct {
	expStore  store.IExperienceStore
	taskStore store.ITaskStore
	registry  *config.Registry
	jit       *jit.JITManager
	logger    *obs.Logger
	mbStore   *store.MemoryBankStore // optional: for user profile extraction
	wg        sync.WaitGroup         // audit M7: track inner goroutines
}

// SetMemoryBankStore wires the MemoryBankStore for user profile extraction.
// Called after construction to avoid changing NewDirectedEngine's signature.
func (re *ReflectionEngine) SetMemoryBankStore(mb *store.MemoryBankStore) {
	re.mbStore = mb
}

func NewReflectionEngine(
	es store.IExperienceStore,
	ts store.ITaskStore,
	reg *config.Registry,
	jit *jit.JITManager,
	logger *obs.Logger,
) *ReflectionEngine {
	// Reflection also queries generated skills (novelty check, crystallization
	// dedup), so it needs the same dead-JIT filtering as the spawn path.
	if es != nil && reg != nil {
		es.SetSkillLivenessProbe(func(id string) bool { return reg.GetMCP(id) != nil })
	}
	return &ReflectionEngine{
		expStore:  es,
		taskStore: ts,
		registry:  reg,
		jit:       jit,
		logger:    logger,
	}
}

// ReflectOnTask is the entry point called after a task reaches terminal state.
// lifecycleCtx is the engine's lifecycle context — inner goroutines (hybrid
// merge, crystallization) derive their timeouts from it so they exit on
// shutdown instead of running for up to 5 minutes on a dead engine (audit C2).
func (re *ReflectionEngine) ReflectOnTask(lifecycleCtx context.Context, graph *schemas.TaskGraph) {
	if re == nil || graph == nil || len(graph.Steps) == 0 {
		taskID := ""
		if graph != nil {
			taskID = graph.TaskID
		}
		re.logObservation("reflection_skipped", taskID, "empty_graph")
		return
	}
	// Nil-guard: reflection fundamentally needs these stores and a registry.
	if re.taskStore == nil || re.expStore == nil || re.registry == nil {
		re.logObservation("reflection_skipped", graph.TaskID, "dependencies_unavailable")
		return
	}

	// Bound the entire reflection pass so background stores can't hang forever.
	// audit C3: derive from lifecycleCtx so reflection cancels on engine Stop()
	ctx, cancel := context.WithTimeout(lifecycleCtx, 30*time.Second)
	defer cancel()

	// 1. Extract step records
	records := make([]store.StepRecord, 0, len(graph.Steps))

	// Determine overall task type from completed steps
	var completedCaps []string
	for _, step := range graph.Steps {
		if step.Status != schemas.StepPending && step.Status != schemas.StepRunning {
			re.registry.Mu.RLock()
			role := re.registry.Roles[step.RoleID]
			re.registry.Mu.RUnlock()
			if role != nil {
				completedCaps = append(completedCaps, role.BaseCapability)
			}
		}
	}
	taskType := strings.Join(completedCaps, "+")
	if taskType == "" {
		taskType = "unknown"
	}

	// audit P-H3: batch-fetch all OK step traces in one query instead of N.
	okStepIDs := make([]string, 0, len(graph.Steps))
	for _, step := range graph.Steps {
		if step.Status == schemas.StepOK {
			okStepIDs = append(okStepIDs, step.ID)
		}
	}
	stepResultBatch, batchErr := re.taskStore.GetBatch(ctx, graph.TaskID, okStepIDs)
	if batchErr != nil {
		re.logObservation("reflection_batch_failed", graph.TaskID, batchErr.Error())
		stepResultBatch = nil
	}

	for _, step := range graph.Steps {
		if step.Status == schemas.StepPending || step.Status == schemas.StepRunning {
			continue
		}

		// Resolve capability and skills via registry
		capability := "unknown"
		skills := []string{}
		re.registry.Mu.RLock()
		if role, ok := re.registry.Roles[step.RoleID]; ok {
			capability = role.BaseCapability
			skills = append([]string{}, role.BoundSkills...)
		}
		re.registry.Mu.RUnlock()
		skills = append(skills, step.AdditionalSkills...)
		skills = creditExposedSkills(skills, re.expStore.TakeSkillExposures(graph.TaskID, step.ID))
		conf := 0.0
		if step.Confidence != nil {
			conf = *step.Confidence
		}

		// Retrieve trace from TaskStore (audit P-H3: use batch-fetched results)
		var trace []store.ToolInteraction
		if step.Status == schemas.StepOK {
			if res := stepResultBatch[step.ID]; res != nil {
				trace = res.Trace
			}
		}

		// ── JIT Auto-Promotion Capture (ADDED 2026-09-06) ────────────────
		// Surface dynamically generated tools found in a successful trace so
		// maybePromoteSkill's usage gate can see them (see
		// captureTraceJITSkills).
		if step.Status == schemas.StepOK {
			skills = re.captureTraceJITSkills(ctx, capability, step.Task, trace, skills)
		}

		// P1: Set execution evidence. A step is "verified" when we have
		// independent confirmation it actually worked — not just the
		// scheduler's Status field. The simplest available signal is a
		// recorded Trace (tool-call log): if we can see what tools were
		// called and the step succeeded, that's execution evidence.
		// Steps without Trace (e.g. pure-reasoning steps with no tool
		// calls) are unverified — we have only the model's self-report.
		// Spec: docs/completed/2026-11-27/MEMORY_TWO_TIER_KEY.md §5
		verified := false
		evidence := ""
		if step.Status == schemas.StepOK && len(trace) > 0 {
			verified = true
			evidence = "trace_recorded"
		}

		records = append(records, store.StepRecord{
			StepID:         step.ID,
			RoleID:         step.RoleID,
			ModelID:        step.ModelID,
			Skills:         skills,
			Capability:     capability,
			Confidence:     conf,
			Status:         string(step.Status),
			RetryCount:     step.RetryCount,
			MissingContext: step.MissingCtx,
			TaskType:       taskType,
			Task:           step.Task,
			Trace:          trace,
			LastError:      step.TriggerError,  // Pass the triggering signal (ADDED 2026-08-16)
			StatesVisited:  step.StatesVisited, // PGPO (ADDED 2026-09-08)
			Embedding:      step.Embedding,
			EmbeddingModel: step.EmbeddingModel,
			Verified:       verified,
			Evidence:       evidence,
		})
	}

	// 2. Reconstruct decisions
	decisions := make([]map[string]any, 0)
	for _, step := range graph.Steps {
		if step.Status == schemas.StepSkipped {
			decisions = append(decisions, map[string]any{
				"decision_type": schemas.DecisionStepFailed,
				"role_id":       step.RoleID,
				"choice":        "skip",
				"proposer":      "agent",
				"decider":       "agent",
			})
		}

		// ACAIS: Detect environment failures for architectural awareness
		if step.Status == schemas.StepBlocked && strings.Contains(step.LastError, "missing dependency:") {
			parts := strings.Split(step.LastError, "missing dependency: ")
			if len(parts) > 1 {
				cmd := strings.TrimSpace(parts[1])
				re.expStore.RecordEnvironmentIssue(ctx, cmd, step.LastError)
			}
		}
	}

	overallConf := 0.0
	if graph.OverallConfidence != nil {
		overallConf = *graph.OverallConfidence
	}

	// FIX (2026-08-07, per Connor): light task-level credit assignment must
	// not penalize a skill/role for an infrastructure-caused failure it had
	// no control over (rate limits, auth/credential trouble, transient
	// network errors, a missing environment dependency). Scan every failing
	// step's LastError through the same classifyError taxonomy the
	// scheduler's own retry logic already uses (core/failure_classify.go) --
	// attributableFailure is true only if at least one failing step's error
	// does NOT fall into one of those infra-noise classes, i.e. there is a
	// positive signal the failure reflects on skill/role choice, not just an
	// absence of evidence either way. When ambiguous (no failing steps had a
	// LastError at all, or classification can't tell), this stays false --
	// under-penalizing on uncertain signal is the safer default.
	attributableFailure := false
	if graph.Status != schemas.GraphCompleted {
		for _, step := range graph.Steps {
			if step.LastError == "" {
				continue
			}
			if triageFailure(step.LastError) == TriageSkillDefect {
				attributableFailure = true
			}
		}
	}

	// 3. Commit to Experience Store
	experienceRecords := make([]store.StepRecord, 0, len(records))
	for _, rec := range records {
		if rec.Status == string(schemas.StepOK) || rec.Status == string(schemas.StepSkipped) {
			experienceRecords = append(experienceRecords, rec)
		}
	}
	if err := re.expStore.RecordTaskCompletion(
		ctx,
		graph.TaskID,
		experienceRecords,
		overallConf,
		decisions,
		graph.Status == schemas.GraphCompleted,
		attributableFailure,
	); err != nil {
		re.logObservation("reflection_record_failed", graph.TaskID, err.Error())
	}

	// Prune old/poor skills
	pruned := re.expStore.PruneSkills()
	if len(pruned) > 0 {
		var ops []config.PatchOp
		for _, id := range pruned {
			ops = append(ops, config.PatchOp{Op: config.OpRemove, Path: "/skills/" + id})
		}
		if err := re.registry.CommitOps(ops, "reflection_engine", ""); err != nil {
			fmt.Printf("[Reflection] Failed to prune skills via WAL: %v\n", err)
		}
	}

	// ── DarwinX Hybrid Merge (ADDED 2026-08-19) ──────────────────────────
	// Scan for complementary skill variants to merge their strengths.
	// Use a bounded context so the goroutine can't hang forever.
	// FIX (audit C2): derive from lifecycleCtx so shutdown cancels this.
	// FIX (audit M7): track with wg so Stop() waits for it.
	re.wg.Add(1)
	go func() {
		defer re.wg.Done()
		defer func() {
			if r := recover(); r != nil {
				log.Printf("PANIC in ReflectionEngine crystallization: %v\n%s", r, debug.Stack())
			}
		}()
		gctx, gcancel := context.WithTimeout(lifecycleCtx, 5*time.Minute)
		defer gcancel()
		re.ScanForHybridMerge(gctx)
		re.ScanAndPromoteCompoundSkills(gctx)
		re.expStore.ScanForTermMerge()
		re.expStore.PruneByMetabolicROI()
	}()

	// 4. Update Adaptive Routing Weights
	// audit P-C3: bound concurrent crystallization goroutines to prevent goroutine
	// storms + provider rate limit exhaustion under multi-task load.
	const maxConcurrentCrystallize = 3
	crystSem := make(chan struct{}, maxConcurrentCrystallize)
	for _, rec := range records {
		success := rec.Status == string(schemas.StepOK)
		// We use confidence as the base score for the skill
		for _, skill := range rec.Skills {
			re.expStore.UpdateRouteWeight(ctx, rec.RoleID, rec.ModelID, skill, rec.Capability, rec.Confidence, success)

			// 4a. Check if we should promote a trial skill to permanent
			// Use context to potentially promote skill
			re.maybePromoteSkill(ctx, skill)
		}

		// 5. Crystallize Skill if successful, complex and NOVEL
		if success && len(rec.Trace) > 1 && rec.Confidence > 0.85 {
			if re.isNovelTask(ctx, rec.Task) {
				// Bounded context so crystallization can't hang forever.
				// FIX (audit C2): derive from lifecycleCtx so shutdown cancels this.
				// FIX (audit M7): track with wg so Stop() waits for it.
				select {
				case crystSem <- struct{}{}:
					re.wg.Add(1)
					go func(r store.StepRecord) {
						defer func() {
							if r := recover(); r != nil {
								fmt.Fprintf(os.Stderr, "[reflection] goroutine panic: %v\n%s", r, debug.Stack())
							}
						}()
						defer re.wg.Done()
						defer func() { <-crystSem }()
						gctx, gcancel := context.WithTimeout(lifecycleCtx, 5*time.Minute)
						defer gcancel()
						re.CrystallizeStepToSkill(gctx, r)
					}(rec)
				default:
					// audit P-C3: at concurrency limit — skip, picked up next reflection cycle
				}
			}
		}
	}

	// 6. Extract user profile signals (heuristic, no LLM call).
	// Gated by MemoryBankEnabled (ADDED 2026-10-17).
	if re.mbStore != nil && re.registry != nil && re.registry.System.MemoryBankEnabledEffective() {
		re.extractUserProfile(ctx, graph)
	}
}

// creditExposedSkills appends dynamically retrieved skill IDs that are not
// already present. Those skills are attached only to the spawn prompt, never
// to step.AdditionalSkills, so without this handoff StepRecord.Skills never
// sees them and UsageCount stays 0 (the promotion gate becomes unreachable).
func creditExposedSkills(skills, exposures []string) []string {
	if len(exposures) == 0 {
		return skills
	}
	seen := make(map[string]bool, len(skills)+len(exposures))
	for _, id := range skills {
		seen[id] = true
	}
	for _, id := range exposures {
		if !seen[id] {
			seen[id] = true
			skills = append(skills, id)
		}
	}
	return skills
}

func (re *ReflectionEngine) isNovelTask(ctx context.Context, task string) bool {
	// Simple keyword-based similarity check
	relevant := re.expStore.QueryRelevantSkills(ctx, task, 1)
	return len(relevant) == 0
}

func (re *ReflectionEngine) maybePromoteSkill(ctx context.Context, skillID string) {
	gs, ok := re.expStore.GetGeneratedSkill(skillID)

	if ok && !gs.IsVerified {
		if gs.UsageCount >= 3 && gs.SuccessRate > 0.8 {
			err := re.jit.PromotePermanent(skillID)
			if err == nil {
				re.expStore.UpdateGeneratedSkillVerified(skillID, true)
				re.expStore.PersistAll(ctx)
				re.logger.Log("EventSkillPromoted", "", "", map[string]any{
					"skill_id":     skillID,
					"capability":   gs.Capability,
					"usage_count":  gs.UsageCount,
					"success_rate": gs.SuccessRate,
					"message":      "Skill promoted to permanent after meeting threshold (UsageCount>=3, SuccessRate>0.8)",
				})
			}
		}
	}
}

// extractCodeBlock extracts the content of a fenced code block with the
// given language tag from text. Returns empty string if not found.
func extractCodeBlock(text, lang string) string {
	marker := "```" + lang
	start := strings.Index(text, marker)
	if start == -1 {
		return ""
	}
	rest := text[start+len(marker):]
	if len(rest) > 0 && rest[0] == '\n' {
		rest = rest[1:]
	}
	end := strings.Index(rest, "```")
	if end == -1 {
		return ""
	}
	return strings.TrimSpace(rest[:end])
}

// CrystallizeStepToSkill abstracts a successful execution trace into a reusable tool.
func (re *ReflectionEngine) CrystallizeStepToSkill(ctx context.Context, rec store.StepRecord) {
	// Only proceed if we have a provider to call
	providerCfg := re.registry.GetProvider(re.registry.DefaultProviderName()) // audit H1: locked accessors
	if providerCfg == nil {
		return
	}
	provider, err := providers.Get(providerCfg, re.registry.ExternalRuntimes)
	if err != nil {
		return
	}

	traceBytes, _ := json.MarshalIndent(rec.Trace, "", "  ")

	// ── DarwinX Additive Editing (ADDED 2026-08-19) ──────────────────────
	// Check if a root skill already exists for this capability to enable delta editing
	parentID := re.expStore.RootSkillForCapability(rec.Capability)
	instruction := "Your task is to extract the logic from a successful execution trace and turn it into a reusable, parameterised Lua script."

	if parentID != "" {
		instruction = fmt.Sprintf("A baseline Lua script already exists for capability %q (ID: %s). "+
			"Your task is to analyze the new execution trace and EXTEND the existing logic. "+
			"Do not rewrite from scratch unless necessary; perform an ADDITIVE EDIT that handles the new case while preserving old robustness.",
			rec.Capability, parentID)

		if baseCode, ok := re.skillSource(parentID); ok {
			instruction += fmt.Sprintf("\n\nExisting Baseline Code:\n```lua\n%s\n```", baseCode)
		}

		if parentGS, ok := re.expStore.GetGeneratedSkill(parentID); ok && len(parentGS.Guardrails) > 0 {
			var grBuilder strings.Builder
			grBuilder.WriteString("\n\nGUARDRAILS — the following rules MUST NOT be modified, deleted, or weakened in your output:\n")
			for _, g := range parentGS.Guardrails {
				grBuilder.WriteString("- ")
				grBuilder.WriteString(g)
				grBuilder.WriteString("\n")
			}
			instruction += grBuilder.String()
		}
	}

	system := fmt.Sprintf(`You are an expert automation engineer. %s
The script will be used as a standalone tool. It should handle errors gracefully and provide clear output.

Output exactly two fenced code blocks and nothing else:
1. A `+"```"+`lua block with the Lua script.
2. A `+"```"+`json block with a semantic signature describing the script:
   {"name": "<short name>", "description": "<what it does>", "params": [{"name": "...", "type": "string|number|boolean", "desc": "..."}]}`, instruction)

	user := fmt.Sprintf(`Task: %s
Capability: %s
Trace:
%s

Goal: Write a Lua script (or an extension of the existing one) that achieves this task.
Use variables for any hardcoded values that should be parameters.
Also produce a JSON signature describing the script's purpose and its parameters.`, rec.Task, rec.Capability, string(traceBytes))

	// C6.4: scrub secrets from the prompt before sending to the LLM.
	// This is a background skill-crystallization path that runs after task
	// completion, so the SanitizerProxy vault is already cleared. Use the
	// stateless pattern-based ScrubSecrets instead.
	user = redact.ScrubSecrets(user)

	resp, err := provider.Complete(ctx, providers.CompleteRequest{
		System:    system,
		User:      user,
		Model:     providerCfg.Model,
		MaxTokens: 2048,
		Secrets:   re.registry.Secrets,
	})
	if err != nil || resp.Text == "" {
		return
	}

	// Extract Lua code and JSON signature from the response
	code := extractCodeBlock(resp.Text, "lua")
	if code == "" {
		// Fallback: old format (bare code or single fence without lang tag)
		code = resp.Text
		code = strings.TrimPrefix(code, "```lua")
		code = strings.TrimPrefix(code, "```")
		code = strings.TrimSuffix(code, "```")
		code = strings.TrimSpace(code)
	}
	signature := extractCodeBlock(resp.Text, "json")

	id, err := re.jit.RegisterTool(code, "lua", re.jitTTLFor(false), true)
	if err == nil {
		re.registerAsSkill(ctx, id, rec.Capability, rec.Task, rec.LastError, code, signature)
	}
}

func (re *ReflectionEngine) jitTTLFor(expert bool) time.Duration {
	if re.registry != nil && re.registry.System.DefaultJITTTL > 0 {
		return time.Duration(re.registry.System.DefaultJITTTL) * time.Second
	}
	if expert {
		return 72 * time.Hour
	}
	return 24 * time.Hour
}

func (re *ReflectionEngine) registerAsSkill(ctx context.Context, id, capability, originalTask, failureSignal, sourceCode, signature string) {
	// ── JIT Auto-Promotion Dedup (ADDED 2026-09-06) ─────────────────────
	// If the ID already exists in GeneratedSkills — which happens when a
	// JIT tool gets seeded by the trace-based capture hook in
	// RecordTaskCompletion — we MUST NOT overwrite it here. Crystallize-
	// StepToSkill re-generates a script and calls RegisterTool, which can
	// collide with an existing JIT ID (or worse, replace a healthy
	// success-rate history with a fresh SuccessRate=1.0 entry that
	// artificially boosts the maybePromoteSkill gate). Instead, just
	// nudge UsageCount and return.
	if gs, exists := re.expStore.GetGeneratedSkill(id); exists {
		if strings.HasPrefix(id, "jit_") {
			re.expStore.IncrementGeneratedSkillUsage(id)
			re.expStore.PersistAll(ctx)
			return
		}
		_ = gs // non-JIT duplicate path: fall through to existing logic below
	}
	// ── DarwinX Resampling Check (ADDED 2026-08-19) ──────────────────────
	// Instead of always creating a new random ID, check if a similar Candidate
	// (unverified) skill already exists for this capability to increment its count.
	existingCandidates := re.expStore.QueryRelevantSkills(ctx, originalTask, 1)
	if len(existingCandidates) > 0 {
		candID := existingCandidates[0]
		if gs, ok := re.expStore.GetGeneratedSkill(candID); ok && !gs.IsVerified && gs.Capability == capability {
			// Similar candidate found! Increment its usage and skip registration.
			re.expStore.IncrementGeneratedSkillUsage(candID)
			re.expStore.PersistAll(ctx)
			return
		}
	}

	// Lineage (ADDED 2026-08-01): if a root GeneratedSkill already exists
	// for this capability, the new one is registered as a variant sibling
	// (ParentID set to that root''s ID) instead of an unrelated independent
	// skill. If no root exists yet, this new skill becomes the root itself
	// (parentID left empty). See store.ExperienceStore.PruneSkills for how
	// underperforming variants eventually get archived.
	parentID := re.expStore.RootSkillForCapability(capability)

	var inheritedGuardrails []string
	if parentID != "" {
		if parentGS, ok := re.expStore.GetGeneratedSkill(parentID); ok {
			inheritedGuardrails = parentGS.Guardrails
		}
	}

	newSkill := &config.Skill{
		ID:          id,
		Name:        "Generated: " + id,
		Capability:  capability,
		Description: "Autogenerated from successful task: " + originalTask,
		Implementations: map[string]config.SkillImplementation{
			"default": {
				SystemPrompt: fmt.Sprintf(SysPromptSpecializedTool, id, originalTask),
			},
		},
		Guardrails: inheritedGuardrails,
	}

	skillJSON, _ := json.Marshal(newSkill)
	ops := []config.PatchOp{
		{Op: config.OpAdd, Path: "/skills/" + id, Value: json.RawMessage(skillJSON)},
	}

	if err := re.registry.CommitOps(ops, "reflection_engine", ""); err != nil {
		fmt.Printf("[Reflection] Failed to persist JIT skill via WAL: %v\n", err)
	}

	// Record in ExperienceStore for retrieval
	re.expStore.AddGeneratedSkill(ctx, &store.GeneratedSkill{
		ID:            id,
		ParentID:      parentID,
		Description:   originalTask,
		Capability:    capability,
		UsageCount:    0,
		SuccessRate:   1.0,
		LastUsed:      time.Now(),
		OS:            runtime.GOOS,
		Arch:          runtime.GOARCH,
		Shell:         env.GetShellVersion(),
		FailureSignal: failureSignal,
		SourceText:    sourceCode,
		Signature:     signature,
		Guardrails:    inheritedGuardrails,
	})
}

// FormatOrchestrationBrief produces main agent-friendly text from experience data.
func (re *ReflectionEngine) ScanForHybridMerge(ctx context.Context) {
	// Group skills by capability
	byCap := make(map[string][]string)
	for id, gs := range re.expStore.GetGeneratedSkillsSnapshot() {
		if gs.IsVerified && gs.SuccessRate > 0.8 {
			byCap[gs.Capability] = append(byCap[gs.Capability], id)
		}
	}

	for cap, ids := range byCap {
		if len(ids) < 2 {
			continue
		}
		// If we have 2+ good variants, consider merging them
		re.logger.Log("EventHybridMergePlanned", "", "", map[string]any{
			"capability": cap,
			"variants":   ids,
			"message":    "DarwinX: Multiple successful variants detected. Merging complementary logic into a single expert skill.",
		})

		// Fetch source code for all variants
		sources := make(map[string]string)
		for _, id := range ids {
			if src, ok := re.skillSource(id); ok {
				sources[id] = src
			}
		}

		if len(sources) < 2 {
			continue
		}

		// Invoke LLM to unify them
		re.mergeVariants(ctx, cap, sources)
	}
}

func (re *ReflectionEngine) mergeVariants(ctx context.Context, capability string, sources map[string]string) {
	providerCfg := re.registry.GetProvider(re.registry.DefaultProviderName()) // audit H1: locked accessors
	if providerCfg == nil {
		return
	}
	provider, err := providers.Get(providerCfg, re.registry.ExternalRuntimes)
	if err != nil {
		return
	}

	var sourceList []string
	for id, src := range sources {
		sourceList = append(sourceList, fmt.Sprintf("-- Variant: %s\n%s", id, src))
	}

	system := `You are an expert Lua developer. Your task is to merge multiple Lua script variants into a single, unified, and robust Expert Skill.
The variants all target the same capability but might handle different edge cases or have different implementation strengths.
Unify them into a single script that is:
1. Robust: Handles all cases from all variants.
2. Clean: Removes redundancies.
3. Parameterized: Uses variables for values that might change.

Output exactly two fenced code blocks and nothing else:
1. A ` + "```" + `lua block with the unified Lua script.
2. A ` + "```" + `json block with a semantic signature describing the merged script:
   {"name": "<short name>", "description": "<what it does>", "params": [{"name": "...", "type": "string|number|boolean", "desc": "..."}]}`

	user := fmt.Sprintf("Capability: %s\n\nVariants to merge:\n\n%s", capability, strings.Join(sourceList, "\n\n------------------\n\n"))

	// C6.4: scrub secrets from the prompt before sending to the LLM.
	// Lua code variants may contain hardcoded secrets captured from traces.
	user = redact.ScrubSecrets(user)

	resp, err := provider.Complete(ctx, providers.CompleteRequest{
		System: system,
		User:   user,
		Model:  providerCfg.Model,
		// The reflection emits a Lua provider script, which is a structured
		// document rather than prose. Same reasoning as role generation: the cap
		// is shared with the model's reasoning tokens, so a prose-sized literal
		// truncates the script mid-statement.
		MaxTokens: defaultSpawnOutputTokens,
		Secrets:   re.registry.Secrets,
	})
	if err != nil || resp.Text == "" {
		return
	}

	// Extract Lua code and JSON signature from the response
	code := extractCodeBlock(resp.Text, "lua")
	if code == "" {
		code = resp.Text
		code = strings.TrimPrefix(code, "```lua")
		code = strings.TrimPrefix(code, "```")
		code = strings.TrimSuffix(code, "```")
		code = strings.TrimSpace(code)
	}
	signature := extractCodeBlock(resp.Text, "json")

	id, err := re.jit.RegisterTool(code, "lua", re.jitTTLFor(true), true)
	if err == nil {
		// Register as a NEW verified root skill
		re.registerAsSkill(ctx, id, capability, "Unified Expert Skill via Hybrid Merge", "", code, signature)
		re.expStore.UpdateGeneratedSkillVerified(id, true)
		re.expStore.PersistAll(ctx)

		re.logger.Log("EventHybridMergeCompleted", "", id, map[string]any{
			"capability": capability,
			"message":    "DarwinX: Successfully unified variants into expert skill " + id,
		})
	}
}

func (re *ReflectionEngine) FormatOrchestrationBrief(ctx context.Context, capabilities []string) string {
	brief := re.expStore.GetOrchestrationBrief(ctx, capabilities)

	var lines []string
	lines = append(lines, "## Orchestration Experience Brief\n")

	// 1. Similar Patterns
	patterns, ok := brief["similar_patterns"].([]map[string]any)
	if ok && len(patterns) > 0 {
		lines = append(lines, "### Similar Past Task Patterns")
		for _, p := range patterns {
			taskType, _ := p["task_type"].(string)
			avgConf, _ := p["avg_confidence"].(float64)
			sampleCount, _ := p["sample_count"].(int)
			matchScore, _ := p["match_score"].(float64)

			lines = append(lines, fmt.Sprintf("- **%s** — avg confidence %.0f%%, %d runs, match score %.0f%%",
				taskType, avgConf*100, sampleCount, matchScore*100))

			seq, _ := p["step_sequence"].([]map[string]any)
			lines = append(lines, "  Suggested step sequence:")
			for _, s := range seq {
				roleID, _ := s["role_id"].(string)
				cap, _ := s["capability"].(string)
				skills, _ := s["skills"].([]string)
				skillsStr := strings.Join(skills, ", ")
				if skillsStr == "" {
					skillsStr = "base only"
				}
				lines = append(lines, fmt.Sprintf("    → role `%s` [%s] — skills: %s", roleID, cap, skillsStr))
			}
		}
		lines = append(lines, "")
	}

	// 2. Role Advice
	roleAdvice, ok := brief["role_advice"].(map[string]any)
	if ok && len(roleAdvice) > 0 {
		lines = append(lines, "### Role Performance History")
		for roleID, adviceAny := range roleAdvice {
			advice, ok := adviceAny.(map[string]any)
			if !ok || advice["experience"] == "none" {
				lines = append(lines, fmt.Sprintf("- `%s`: no history yet", roleID))
				continue
			}

			runs, _ := advice["total_runs"].(int)
			rate, _ := advice["success_rate"].(float64)
			avgConf, _ := advice["avg_confidence"].(float64)

			lines = append(lines, fmt.Sprintf("- `%s`: %d runs, success rate %.0f%%, avg confidence %.0f%%",
				roleID, runs, rate*100, avgConf*100))

			combos, _ := advice["recommended_skill_combos"].([][]string)
			if len(combos) > 0 {
				var comboStrs []string
				for i := 0; i < len(combos) && i < 2; i++ {
					comboStrs = append(comboStrs, strings.Join(combos[i], " + "))
				}
				lines = append(lines, fmt.Sprintf("  ✓ Best skill combos: %s", strings.Join(comboStrs, ", ")))
			}

			missing, _ := advice["common_missing_context"].([]string)
			if len(missing) > 0 {
				var missingStr []string
				for i := 0; i < len(missing) && i < 3; i++ {
					missingStr = append(missingStr, missing[i])
				}
				lines = append(lines, fmt.Sprintf("  ⚠ Often missing: %s", strings.Join(missingStr, ", ")))
			}
		}
		lines = append(lines, "")
	}

	// 3. Skill Recommendations
	skillRecs, ok := brief["skill_recommendations_by_capability"].(map[string]any)
	if ok && len(skillRecs) > 0 {
		lines = append(lines, "### Skill Recommendations by Capability")
		for cap, recsAny := range skillRecs {
			recs, ok := recsAny.([]map[string]any)
			if !ok || len(recs) == 0 {
				continue
			}
			var recStrs []string
			for _, r := range recs {
				sid, _ := r["skill_id"].(string)
				delta, _ := r["avg_confidence_improvement"].(float64)
				recStrs = append(recStrs, fmt.Sprintf("`%s` (+%.0f%%)", sid, delta*100))
			}
			lines = append(lines, fmt.Sprintf("- **%s**: consider adding %s", cap, strings.Join(recStrs, ", ")))
		}
		lines = append(lines, "")
	}

	// 4. Infrastructure Alerts
	infraAlerts, ok := brief["infrastructure_alerts"].(map[string]any)
	if ok && len(infraAlerts) > 0 {
		lines = append(lines, "### ⚠️ Infrastructure & Environment Alerts")
		for cmd, alertAny := range infraAlerts {
			alert, ok := alertAny.(map[string]any)
			if !ok {
				continue
			}
			msg, _ := alert["message"].(string)
			count, _ := alert["count"].(int)
			last, _ := alert["last_seen"].(time.Time)

			lines = append(lines, fmt.Sprintf("- **Command `%s`** — failed %d times. Last seen: %s",
				cmd, count, last.Format("2006-01-02 15:04")))
			lines = append(lines, fmt.Sprintf("  Error: %s", msg))
		}
		lines = append(lines, "")
	}

	if len(lines) <= 1 {
		return "_No experience data yet. Brief will populate after first task._"
	}

	return strings.Join(lines, "\n")
}

// isOutcomeDependent checks if toolA has divergent successors across runs.
// If toolA is followed by multiple different tools (with significant frequency),
// the sequence is outcome-dependent and should NOT be crystallized into a
// black-box compound skill — the agent needs to adapt based on intermediate results.
// See docs/completed/2026-09-15/OUTCOME_DEPENDENT_CRYSTALLIZATION_DESIGN.md
func (re *ReflectionEngine) isOutcomeDependent(ctx context.Context, toolA string) bool {
	partners, err := re.expStore.GetCooccurrencePartners(ctx, toolA, 3)
	if err != nil {
		return false // on error, don't block crystallization
	}
	// If toolA is followed by more than one distinct tool, it's outcome-dependent
	return len(partners) > 1
}

// ScanAndPromoteCompoundSkills scans the tool_cooccurrence table for high-frequency
// tool pairs and auto-crystallizes them into compound skills. A compound skill
// is a JSON file in workspace/skills/ that describes a proven tool sequence.
// Threshold: co_count >= 5 AND success_rate >= 0.85.
// ADDED (2026-09-13) — see docs/completed/2026-09-13/COMPOUND_SKILLS_DESIGN.md
// GUARDED (2026-09-15) — outcome-dependent pairs are skipped per OUTCOME_DEPENDENT_CRYSTALLIZATION_DESIGN.md
func (re *ReflectionEngine) ScanAndPromoteCompoundSkills(ctx context.Context) {
	candidates, err := re.expStore.GetCompoundCandidates(ctx, 5, 0.85)
	if err != nil {
		re.logger.Log("EventCompoundSkillError", "", "", map[string]any{"err": err.Error()})
		return
	}
	if len(candidates) == 0 {
		return
	}

	skillsDir := re.registry.SkillsDir
	if skillsDir == "" {
		return
	}

	for _, c := range candidates {
		// ── Outcome-Dependent Non-Crystallization Guard ──
		// If ToolA is followed by multiple different tools across runs,
		// the sequence is outcome-dependent — keep it decomposed so the
		// online controller can adapt based on intermediate results.
		if re.isOutcomeDependent(ctx, c.ToolA) {
			re.logger.Log("EventCompoundSkillSkippedOutcomeDependent", "", "", map[string]any{
				"tool_a":   c.ToolA,
				"tool_b":   c.ToolB,
				"co_count": c.CoCount,
			})
			continue
		}

		skillID := fmt.Sprintf("compound_%s_%s", c.ToolA, c.ToolB)

		// audit CRIT-3 (2026-10-08): lock registry.Skills read — races with config watcher.
		re.registry.Mu.RLock()
		_, exists := re.registry.Skills[skillID]
		re.registry.Mu.RUnlock()
		if exists {
			continue
		}

		skill := config.Skill{
			ID:          skillID,
			Name:        fmt.Sprintf("Compound: %s → %s", c.ToolA, c.ToolB),
			Capability:  "compound",
			Description: fmt.Sprintf("Auto-crystallized from %d co-occurrences (%.0f%% success rate). Executes %s then %s.", c.CoCount, c.SuccessRate()*100, c.ToolA, c.ToolB),
			Requires:    []string{c.ToolA, c.ToolB},
			InputSchema: map[string]any{
				"task": map[string]any{"type": "string", "description": "The compound task to execute"},
			},
			OutputSchema: map[string]any{
				"result": map[string]any{"type": "any"},
			},
		}

		skillJSON, err := json.MarshalIndent(skill, "", "  ")
		if err != nil {
			continue
		}

		skillPath := filepath.Join(skillsDir, skillID+".json")
		if err := os.WriteFile(skillPath, skillJSON, 0644); err != nil {
			re.logger.Log("EventCompoundSkillError", "", "", map[string]any{
				"skill_id": skillID,
				"err":      err.Error(),
			})
			continue
		}

		skill.InitFilter()
		// audit CRIT-2 (2026-10-08): lock registry.Skills write — races with config watcher.
		re.registry.Mu.Lock()
		re.registry.Skills[skillID] = &skill
		re.registry.Mu.Unlock()

		re.logger.Log("EventCompoundSkillPromoted", "", "", map[string]any{
			"skill_id":     skillID,
			"tool_a":       c.ToolA,
			"tool_b":       c.ToolB,
			"co_count":     c.CoCount,
			"success_rate": c.SuccessRate(),
		})
	}
}

// extractUserProfile analyzes a completed task graph and merges user profile
// findings into the MemoryBank. Uses heuristics — no LLM call needed.
//
// Extracted signals:
//   - Expertise: from role.BaseCapability of completed steps
//   - Preferences: from tool usage patterns (e.g. execute_code language)
//   - Past Delegations: from step task descriptions (capped at 10)
//
// Merge strategy: load existing profile, add only new items (dedup),
// cap each list at 10, save. Safe to call concurrently (MemoryBankStore
// has its own mutex).
func (re *ReflectionEngine) extractUserProfile(ctx context.Context, graph *schemas.TaskGraph) {
	if re.mbStore == nil {
		return
	}

	// Load existing profile.
	mb, err := re.mbStore.Load()
	if err != nil || mb == nil {
		return
	}
	up := mb.UserProfile

	// Extract expertise from role capabilities.
	for _, step := range graph.Steps {
		if step.Status != schemas.StepOK && step.Status != schemas.StepPartial {
			continue
		}
		if step.RoleID != "" {
			re.registry.Mu.RLock()
			if role := re.registry.Roles[step.RoleID]; role != nil && role.BaseCapability != "" {
				up.Expertise = appendUnique(up.Expertise, role.BaseCapability, 10)
			}
			re.registry.Mu.RUnlock()
		}
		// Extract preferences from task description keywords.
		taskLower := strings.ToLower(step.Task)
		if strings.Contains(taskLower, "python") {
			up.Preferences = appendUnique(up.Preferences, "prefers Python", 10)
		}
		if strings.Contains(taskLower, "javascript") || strings.Contains(taskLower, "node") {
			up.Preferences = appendUnique(up.Preferences, "uses JavaScript", 10)
		}
		if strings.Contains(taskLower, "react") {
			up.Preferences = appendUnique(up.Preferences, "uses React", 10)
		}
		// Extract past delegation summary from task description.
		if step.Task != "" {
			summary := step.Task
			if len(summary) > 80 {
				summary = summary[:77] + "..."
			}
			up.PastDelegations = appendUnique(up.PastDelegations, summary, 10)
		}
	}

	// Only save if something changed.
	if len(up.Expertise) != len(mb.UserProfile.Expertise) ||
		len(up.Preferences) != len(mb.UserProfile.Preferences) ||
		len(up.PastDelegations) != len(mb.UserProfile.PastDelegations) {
		if err := re.mbStore.SaveUserProfile(up); err != nil {
			log.Printf("[reflection] SaveUserProfile failed: %v", err)
		}
	}
}

// appendUnique appends item to list if not already present, capping at maxItems.
func appendUnique(list []string, item string, maxItems int) []string {
	for _, existing := range list {
		if existing == item {
			return list
		}
	}
	if len(list) >= maxItems {
		return list
	}
	return append(list, item)
}