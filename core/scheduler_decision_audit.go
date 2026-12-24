package core

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
	"sync"

	"github.com/daybeam/vortex/core/obs"
	"github.com/daybeam/vortex/core/verify"
	"github.com/daybeam/vortex/pkg/jsonrepair"
	"github.com/daybeam/vortex/schemas"
)

// scheduler_decision_audit.go — Phase 3: Semantic audit pipeline.
// Extracted from scheduler_decision.go per GOD_CLASS_REFLECTION_EXECUTION_PLAN.md.
// Contains: verifyExitCriteria and its helpers (runCriticAudit,
// runProposerSynthesize, executeDebateAndAudit, generateDynamicRubrics, joinCaps).

// regexCache caches compiled exit-criteria regexes by pattern to avoid
// recompilation on every audit check (audit P2).
//
// Boundedness: keys are exit-criteria pattern strings, which originate from
// role/SOP config (fixed vocabulary) and LLM-generated PlanDAG exit criteria.
// In practice the set is small and reusable; the cache is unbounded in theory
// but bounded by the distinct-criteria vocabulary in the deployment.
//
// audit P3: added size cap (regexCacheMaxEntries). When exceeded, the cache
// is cleared entirely — safe because regex compilation is deterministic and
// callers will simply recompile on next use.
const regexCacheMaxEntries = 500

var regexCache sync.Map     // map[string]*regexp.Regexp
var regexCacheMu sync.Mutex // protects size-check-and-clear in compileRegexCache

// compileRegexCache returns a cached compiled regex, compiling on first use.
func compileRegexCache(pattern string) (*regexp.Regexp, error) {
	if v, ok := regexCache.Load(pattern); ok {
		return v.(*regexp.Regexp), nil
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, err
	}
	// audit P3: enforce size cap to prevent unbounded growth from
	// LLM-generated exit criteria. Clearing is safe — callers recompile.
	// audit FIX: mutex around count-and-clear eliminates TOCTOU race where
	// entries added between count and clear were lost.
	actual, loaded := regexCache.LoadOrStore(pattern, re)
	if !loaded {
		regexCacheMu.Lock()
		count := 0
		regexCache.Range(func(_, _ any) bool {
			count++
			return true
		})
		if count > regexCacheMaxEntries {
			// audit FIX (2026-11-21): was clearing ALL entries (cliff-edge →
			// thundering herd of recompilation on next use). Delete half to
			// spread the recompilation cost across subsequent calls. sync.Map
			// iteration order is randomized, so this keeps a random half.
			deleted := 0
			regexCache.Range(func(k, _ any) bool {
				if deleted >= count/2 {
					return false
				}
				regexCache.Delete(k)
				deleted++
				return true
			})
			// Ensure the just-added pattern survives even if it was in
			// the deleted half.
			regexCache.Store(pattern, re)
		}
		regexCacheMu.Unlock()
	}
	return actual.(*regexp.Regexp), nil
}

// Spawn wraps unstructured model text as {"raw": ...}; auditing the whole map
// makes even a valid PASS response fail its prefix check.
func semanticAuditOutputText(result map[string]any) string {
	if raw, ok := result["raw"].(string); ok {
		return raw
	}
	return fmt.Sprintf("%v", result)
}

// buildCriticAuditPrompt constructs the critic audit prompt string.
// Extracted from runCriticAudit for testability — allows verifying that
// Charter injection (§一) works without needing a full Spawner setup.
func buildCriticAuditPrompt(graph *schemas.TaskGraph, step *schemas.Step, content string) string {
	charterSection := ""
	if graph.Charter != nil {
		if ct := graph.Charter.CharterPrompt(MaxCharterChars); ct != "" {
			charterSection = fmt.Sprintf("\nTASK CHARTER (invariants the output must not violate):\n%s\n", ct)
		}
	}
	return fmt.Sprintf(`You are a strict security and correctness auditor.
Evaluate if the following agent output successfully satisfies the criteria for task: "%s".

CRITERIA / EXIT CRITERIA:
%s
%s
AGENT OUTPUT:
%s

Respond ONLY with 'PASS' or 'FAIL: <category>: <reason>'.
Categories: TIMEOUT, PERMISSION, CONFLICT, LOGIC, SCHEMA`, step.Task, step.ExitCriteria, charterSection, content)
}

// buildSemanticAuditPrompt constructs the semantic audit prompt string used by
// verifyExitCriteria Case 3. Extracted for testability — allows verifying
// Charter injection (§一) without needing a full Spawner setup.
func buildSemanticAuditPrompt(graph *schemas.TaskGraph, step *schemas.Step, content, dynamicRules string) string {
	charterSection := ""
	if graph.Charter != nil {
		if ct := graph.Charter.CharterPrompt(MaxCharterChars); ct != "" {
			charterSection = fmt.Sprintf("\nTASK CHARTER (invariants the output must not violate):\n%s\n", ct)
		}
	}
	return fmt.Sprintf(`You are a strict security and correctness auditor. 
Evaluate if the following agent output successfully satisfies the criteria for task: "%s".

CRITERIA / EXIT CRITERIA:
%s
%s
AGENT OUTPUT:
%s

STRICT RULES TO FAIL (Respond 'FAIL: LOGIC: <reason>'):
%s

Respond ONLY with 'PASS' or 'FAIL: <category>: <reason>'.
Categories: TIMEOUT, PERMISSION, CONFLICT, LOGIC, SCHEMA`, step.Task, step.ExitCriteria, charterSection, content, dynamicRules)
}

// runCriticAudit runs a single VerifierModel audit pass on the given content.
// Returns (passed, critiqueText, failureType).
func (s *DirectedEngine) runCriticAudit(ctx context.Context, graph *schemas.TaskGraph, step *schemas.Step, content string) (bool, string, schemas.VerificationFailureType) {
	auditPrompt := buildCriticAuditPrompt(graph, step, content)

	auditRes, err := s.spawnAux(ctx, &SpawnRequest{
		TaskID:           graph.TaskID,
		StepID:           step.ID + "_critic",
		RoleID:           "auditor",
		ProviderOverride: step.VerifierProvider,
		ModelOverride:    step.VerifierModel,
		SubmitterIsAdmin: graph.SubmitterIsAdmin,
		OwnerID:          graph.OwnerID,
		Task:             auditPrompt,
		RoutingMode:      schemas.RoutingModeLegacy,
		Hub:              NewContextHub(s.registry, graph, s.expStore),
	})
	if err != nil {
		return false, fmt.Sprintf("critic error: %v", err), schemas.FailureLogicError
	}
	auditText := semanticAuditOutputText(auditRes.Output.Result)
	upperText := strings.ToUpper(auditText)
	if strings.HasPrefix(upperText, "PASS") {
		return true, "", schemas.FailureNone
	}
	failType := schemas.FailureLogicError
	if strings.Contains(upperText, "TIMEOUT") {
		failType = schemas.FailureTimeout
	} else if strings.Contains(upperText, "PERMISSION") || strings.Contains(upperText, "ACCESS DENIED") {
		failType = schemas.FailurePermission
	} else if strings.Contains(upperText, "CONFLICT") {
		failType = schemas.FailureConflict
	} else if strings.Contains(upperText, "SCHEMA") || strings.Contains(upperText, "JSON") {
		failType = schemas.FailureSchemaViolation
	}
	return false, auditText, failType
}

// runProposerSynthesize asks the main model to revise its output given the critique.
// Returns the revised content.
func (s *DirectedEngine) runProposerSynthesize(ctx context.Context, graph *schemas.TaskGraph, step *schemas.Step, currentContent, critique string) (string, error) {
	synthPrompt := fmt.Sprintf(`You previously produced the following output for task: "%s".

YOUR PREVIOUS OUTPUT:
%s

A cross-family critic model has reviewed your output and found these issues:
%s

Please produce a REVISED output that addresses all the critic's concerns.
Output ONLY the revised result, no explanations.`, step.Task, currentContent, critique)

	res, err := s.spawnAux(ctx, &SpawnRequest{
		TaskID:      graph.TaskID,
		StepID:      step.ID + "_synthesize",
		RoleID:      step.RoleID,
		Task:        synthPrompt,
		RoutingMode: schemas.RoutingModeLegacy,
		Hub:         NewContextHub(s.registry, graph, s.expStore),
	})
	if err != nil {
		return currentContent, err
	}
	// audit L-NEW-9: Spawn can return (nil, nil) when an external
	// interceptor short-circuits. Guard to prevent nil deref panic.
	if res == nil {
		return currentContent, fmt.Errorf("synthesize_audit: spawn returned nil result for step %s", step.ID)
	}
	return fmt.Sprintf("%v", res.Output.Result), nil
}

// executeDebateAndAudit runs the Proposer→Critic→Synthesizer debate loop.
// Design ref: docs/completed/2026-09-14/CROSS_FAMILY_DEBATE_DESIGN.md
// Hard-capped at 2 rounds. Budget-guarded by the existing BudgetGuard.
func (s *DirectedEngine) executeDebateAndAudit(ctx context.Context, graph *schemas.TaskGraph, step *schemas.Step, result *SpawnResult) (bool, string, schemas.VerificationFailureType) {
	// L-N16 (2026-10-04): Guard against nil result. Without this, the
	// result.Output access below panics. Spawn no longer returns (nil, nil)
	// after L-N12, but this is defensive against future callers.
	if result == nil {
		return false, "", schemas.FailureNone
	}

	// audit L-3.4: ensure Result map is initialized to prevent nil map panic
	// when writing debate_content at lines 147/169.
	if result.Output.Result == nil {
		result.Output.Result = make(map[string]any)
	}
	s.logger.Log(obs.EventDebateStarted, graph.TaskID, step.ID, map[string]any{
		"proposer": step.ProviderOverride,
		"critic":   step.VerifierModel,
	})

	currentContent := fmt.Sprintf("%v", result.Output.Result)
	rounds := step.MaxDebateRounds
	if rounds <= 0 {
		rounds = 1
	}
	if rounds > 2 {
		rounds = 2 // hard cap
	}

	var lastCritique string
	var lastFailType schemas.VerificationFailureType

	for r := 1; r <= rounds; r++ {
		passed, critique, failType := s.runCriticAudit(ctx, graph, step, currentContent)
		lastCritique = critique
		lastFailType = failType

		s.logger.Log(obs.EventDebateCritiqueReceived, graph.TaskID, step.ID, map[string]any{
			"round":    r,
			"passed":   passed,
			"critique": critique,
		})

		if passed {
			s.logger.Log(obs.EventDebateConcluded, graph.TaskID, step.ID, map[string]any{
				"consensus_round": r,
				"outcome":         "pass",
			})
			result.Output.Result["debate_content"] = currentContent
			return true, "", schemas.FailureNone
		}

		if r < rounds {
			revised, err := s.runProposerSynthesize(ctx, graph, step, currentContent, critique)
			if err != nil {
				s.logger.Log(obs.EventDebateConcluded, graph.TaskID, step.ID, map[string]any{
					"outcome": "synthesize_error",
					"error":   err.Error(),
				})
				return false, critique, failType
			}
			currentContent = revised
		}
	}

	s.logger.Log(obs.EventDebateConcluded, graph.TaskID, step.ID, map[string]any{
		"outcome":       "fail",
		"rounds":        rounds,
		"last_critique": lastCritique,
	})
	result.Output.Result["debate_content"] = currentContent
	return false, lastCritique, lastFailType
}

// validateArtifactContract is the Case 1 deterministic artifact contract
// validation, extracted so tests can call the real production path instead
// of a verbatim copy (fixes audit T-C05). Returns (ok, reason, failType).
func validateArtifactContract(graph *schemas.TaskGraph, step *schemas.Step) (bool, string, schemas.VerificationFailureType) {
	if len(step.OutputContract.RequiredFields) > 0 || len(step.OutputContract.TypeSchema) > 0 {
		for _, of := range graph.OutputFiles {
			if of.StepID != step.ID || !of.IsPrimary {
				continue
			}
			ephAc := schemas.ArtifactContract{
				Path:           of.Path,
				RequiredFields: step.OutputContract.RequiredFields,
				TypeSchema:     step.OutputContract.TypeSchema,
			}
			if err := verify.ValidateArtifact(ephAc); err != nil {
				return false, fmt.Sprintf("artifact contract violated: %s", err.Error()),
					schemas.FailureSchemaViolation
			}
		}
	}
	return true, "", schemas.FailureNone
}

// auditGateNeeded reports whether a completed step carries any verification
// intent that must run the tiered audit gate (verifyExitCriteria).
//
// Register O66 (2026-12-22): this predicate was previously inlined —
// identically — at both gate call sites (scheduler_dag_exec_success.go,
// scheduler_submit_fastpath.go) with only three fields. A checks-only step
// (deterministic_checks set, no exit_criteria / require_audit / verifier_model)
// never triggered the gate, so its checks were silently skipped and the step
// passed unverified — while the planner contract (scheduler_planner.go hard
// rule 8) promised exactly that zero-token path. The fourth field was the seam
// between O47's trigger fix and O1's declaration-channel fix. Any new
// verification field must be added HERE, never at the call sites.
func auditGateNeeded(step *schemas.Step) bool {
	return step.ExitCriteria != "" || step.RequireAudit || step.VerifierModel != "" ||
		len(step.DeterministicChecks) > 0
}

func (s *DirectedEngine) verifyExitCriteria(ctx context.Context, graph *schemas.TaskGraph, step *schemas.Step, result *SpawnResult) (bool, string, schemas.VerificationFailureType) {
	output := result.Output
	content := fmt.Sprintf("%v", output.Result)

	// Case 1: Deterministic Artifact Contract validation (ADDED 2026-08-27)
	// Artifact Constraint Shield (arXiv:2608.24569)
	// Zero cost, zero LLM hallucination — runs before any VerifierModel audit.
	// NOTE: graph.Artifacts is only populated inside persistGraph, which runs
	// AFTER this verify call (see scheduler.go executeStep L1607). So we read
	// the step's OutputFiles directly from graph and construct an ephemeral
	// ArtifactContract for validation — no mutation of graph state.
	if ok, reason, failType := validateArtifactContract(graph, step); !ok {
		return false, reason, failType
	}

	// Case 2: Regex/File-based deterministic check (ADDED 2026-09-07)
	// Rationale: deterministic checks are zero-cost and zero-hallucination.
	if strings.HasPrefix(step.ExitCriteria, "regex:") || strings.HasPrefix(step.ExitCriteria, "file:") {
		var checkOK bool
		var checkErr string

		if strings.HasPrefix(step.ExitCriteria, "regex:") {
			pattern := strings.TrimPrefix(step.ExitCriteria, "regex:")
			re, err := compileRegexCache(pattern)
			if err != nil {
				return false, "invalid regex criteria", schemas.FailureLogicError
			}
			checkOK = re.MatchString(content)
			checkErr = "output did not match regex pattern: " + pattern
		} else { // file:
			path := s.taskRelativePath(graph.TaskID, strings.TrimPrefix(step.ExitCriteria, "file:"))
			if info, err := os.Stat(path); err == nil && info.Size() > 1024 {
				checkOK = true
			} else {
				checkOK = false
				checkErr = "file not found or too small: " + path
			}
		}

		s.logger.Log("EventAutoAuditStarted", graph.TaskID, step.ID, map[string]any{
			"checker":  "deterministic",
			"criteria": step.ExitCriteria,
			"matched":  checkOK,
		})

		if checkOK && !step.RequireAudit && step.VerifierModel == "" {
			return true, "", schemas.FailureNone
		}
		if !checkOK && !step.RequireAudit && step.VerifierModel == "" {
			return false, checkErr, schemas.FailureLogicError
		}
		// Audit requested: defer final decision to the semantic verifier below.
	}

	// Case 2.5: Structured Deterministic Checks (ADDED 2026-09-13)
	// Zero-token hard verification via DeterministicVerifier registry.
	// Runs before VerifierModel semantic audit — if any check fails,
	// the step is immediately rejected without spending any LLM tokens.
	// See core/verify/deterministic_verifier.go + docs/TIERED_SHORT_CIRCUIT_AUDIT.md
	if len(step.DeterministicChecks) > 0 {
		for _, check := range step.DeterministicChecks {
			if check.Type == "command_pass" && !graph.SubmitterIsAdmin {
				return false, "deterministic command_pass checks require an admin submitter (O58)", schemas.FailurePermission
			}
		}
		workdir := s.taskRelativePath(graph.TaskID, ".")
		passed, msg, failTypeStr := verify.RunDeterministicChecks(ctx, workdir, step.DeterministicChecks, &verify.TaskCheckContext{Charter: graph.Charter})
		if !passed {
			failType := schemas.FailureLogicError
			if failTypeStr == "schema_violation" {
				failType = schemas.FailureSchemaViolation
			}
			s.logger.Log("DeterministicVerificationFailed", graph.TaskID, step.ID, map[string]any{
				"reason": msg,
			})
			return false, msg, failType
		}
		s.logger.Log("DeterministicVerificationPassed", graph.TaskID, step.ID, nil)
	}

	// Case 3: Semantic Audit with Verifier Model (Relay Model)
	if step.RequireAudit || step.VerifierModel != "" {
		// Cross-Family Debate (ADDED 2026-09-14): when EnableDebate is true,
		// run the Proposer→Critic→Synthesizer loop instead of a single audit.
		// See docs/completed/2026-09-14/CROSS_FAMILY_DEBATE_DESIGN.md
		if step.EnableDebate {
			return s.executeDebateAndAudit(ctx, graph, step, result)
		}
		s.logger.Log("EventAutoAuditStarted", graph.TaskID, step.ID, map[string]any{"model": step.VerifierModel})

		// Phase 2: Dynamic Rubric Generation (Self-Evolution Design)
		var dynamicRules string
		if len(step.DynamicRubrics) > 0 {
			dynamicRules = strings.Join(step.DynamicRubrics, "\n")
		} else {
			// Generate rubrics dynamically based on task intent
			s.logger.Log("EventDynamicRubricGen", graph.TaskID, step.ID, nil)
			rubrics, err := s.generateDynamicRubrics(ctx, graph, step)
			if err == nil && len(rubrics) > 0 {
				step.DynamicRubrics = rubrics
				dynamicRules = strings.Join(rubrics, "\n")
			} else {
				// Fallback to static baseline rules if generation fails
				dynamicRules = "1. If the output claims success without showing actual tool execution results or valid evidence.\n2. If any required field is missing, truncated, or placeholder/dummy data is used."
				if strings.Contains(strings.ToLower(step.Task), "code") || strings.Contains(strings.ToLower(step.Task), "go") || strings.Contains(strings.ToLower(step.Task), "patch") {
					dynamicRules += "\n3. If code changes introduce syntax errors, incomplete implementations, or violate compilation."
				}
			}
		}

		auditPrompt := buildSemanticAuditPrompt(graph, step, content, dynamicRules)

		auditRes, err := s.spawnAux(ctx, &SpawnRequest{
			TaskID:           graph.TaskID,
			StepID:           step.ID + "_audit",
			RoleID:           "auditor",
			ProviderOverride: step.VerifierProvider,
			ModelOverride:    step.VerifierModel,
			SubmitterIsAdmin: graph.SubmitterIsAdmin,
			OwnerID:          graph.OwnerID,
			Task:             auditPrompt,
			RoutingMode:      schemas.RoutingModeLegacy,
			Hub:              NewContextHub(s.registry, graph, s.expStore),
		})
		if err == nil {
			// A spawn that reports success but hands back nothing is still an
			// audit that did not run, and the next line dereferences the result.
			// (Found by the 2026-12-24 diff review: the delegation branch below
			// already tested auditRes for nil, which admits the value can be nil,
			// while the very next statement assumed it cannot.)
			if auditRes == nil {
				s.logger.Log("EventAutoAuditError", graph.TaskID, step.ID, map[string]any{
					"error": "audit spawn returned no result",
				})
				return false, "audit spawn returned no result", schemas.FailureLogicError
			}
			// A delegation hand-over is not an audit verdict.
			//
			// In delegation mode the Spawner never calls a provider: it returns
			// the assembled prompt with StatusDelegationRequired (see
			// spawner_dospawn_delegation.go). Flattening that envelope with %v
			// and running the PASS/FAIL classifier over it produced two wrong
			// consequences at once: the verdict depended on words inside a
			// system prompt (a prompt mentioning "timeout" became a
			// FailureTimeout), and the "reason" written to step.LastError was
			// the entire compiled prompt. guardStepOutput already refuses to
			// judge a hand-over (O16/O21); this is the same rule at the audit
			// seam. The DAG path cannot normally reach here -- handleOutput
			// blocks the step before this gate runs -- so this guards direct
			// callers and any future reordering, and it keeps the failure
			// reason bounded either way.
			if auditRes.Output.Status == schemas.StatusDelegationRequired {
				s.logger.Log("EventAutoAuditError", graph.TaskID, step.ID, map[string]any{
					"error": "audit spawn returned a delegation hand-over",
				})
				return false,
					"audit could not run in-process: the spawner returned a delegation hand-over " +
						"(enable a provider or clear require_audit for delegation mode)",
					schemas.FailureLogicError
			}
			auditText := semanticAuditOutputText(auditRes.Output.Result)
			upperText := strings.ToUpper(strings.TrimSpace(auditText))
			// Strict PASS match: must be exactly "PASS" or start with "PASS "
			// or "PASS\n" — prevents false positives from words like "PASSION"
			// or "PASSED" (which could be a past-tense failure description).
			if upperText == "PASS" || strings.HasPrefix(upperText, "PASS ") || strings.HasPrefix(upperText, "PASS\n") {
				return true, "", schemas.FailureNone
			}

			// Enhanced classification logic (Event-driven recovery seed)
			failType := schemas.FailureLogicError
			if strings.Contains(upperText, "TIMEOUT") {
				failType = schemas.FailureTimeout
			} else if strings.Contains(upperText, "PERMISSION") || strings.Contains(upperText, "ACCESS DENIED") {
				failType = schemas.FailurePermission
			} else if strings.Contains(upperText, "CONFLICT") {
				failType = schemas.FailureConflict
			} else if strings.Contains(upperText, "SCHEMA") || strings.Contains(upperText, "JSON") {
				failType = schemas.FailureSchemaViolation
			}

			return false, auditText, failType
		}
		// O47 P0 FIX: audit Spawn failed — fail-closed. Previously this
		// fell through to Case 4, where empty ExitCriteria returned true,
		// silently passing a step whose audit could not even run.
		s.logger.Log("EventAutoAuditError", graph.TaskID, step.ID, map[string]any{
			"error": err.Error(),
		})
		return false, fmt.Sprintf("audit spawn failed: %v", err), schemas.FailureLogicError
	}

	// Case 4: JSON validation — the meaning of "json" is in verifyJSONCriterion.
	if step.ExitCriteria == "json" {
		return s.verifyJSONCriterion(graph, step, output)
	}

	// Case 4: Substring matching (default)
	if step.ExitCriteria != "" && !strings.Contains(strings.ToLower(content), strings.ToLower(step.ExitCriteria)) {
		return false, fmt.Sprintf("output missing required keyword: %s", step.ExitCriteria), schemas.FailureLogicError
	}

	return true, "", schemas.FailureNone
}

// verifyJSONCriterion is what exit_criteria "json" asserts: the step's result
// payload is JSON. output.Result is a map[string]any, so the %v rendering
// verifyExitCriteria uses everywhere else is `map[k:v]` — which can never parse,
// which made this branch unsatisfiable for every structured result (register O28).
// A structured map is therefore JSON by construction; the only shape carrying raw
// model text is the ParseOutput fallback {"raw": "<snippet>"} (schemas/output.go:370),
// and that is where the check has teeth — and where truncation repair matters.
// Shape validation proper belongs to OutputContract.TypeSchema, which SOPs do not
// fill yet; "json" will not mean "matches a declared schema" until they do.
func (s *DirectedEngine) verifyJSONCriterion(graph *schemas.TaskGraph, step *schemas.Step, output schemas.SubagentOutput) (bool, string, schemas.VerificationFailureType) {
	rawText, isModelText := output.Result["raw"].(string)
	if !isModelText {
		if len(output.Result) == 0 {
			return false, "output is not valid JSON", schemas.FailureSchemaViolation
		}
		return true, "", schemas.FailureNone
	}
	var j any
	if err := json.Unmarshal([]byte(rawText), &j); err != nil {
		// Attempt truncation repair if LLM output was cut by max_tokens.
		// This is a best-effort fallback — if the original parse failed
		// but the repaired version succeeds, we accept it and log the
		// event for observability.
		if repaired, ok := jsonrepair.Repair(rawText); ok {
			if err2 := json.Unmarshal([]byte(repaired), &j); err2 == nil {
				s.logger.Log("EventJSONTruncationRepaired", graph.TaskID, step.ID, map[string]any{
					"original_len":  len(rawText),
					"repaired_len":  len(repaired),
					"exit_criteria": step.ExitCriteria,
				})
				return true, "", schemas.FailureNone
			}
		}
		return false, "output is not valid JSON", schemas.FailureSchemaViolation
	}
	return true, "", schemas.FailureNone
}

func (s *DirectedEngine) generateDynamicRubrics(ctx context.Context, graph *schemas.TaskGraph, step *schemas.Step) ([]string, error) {
	prompt := fmt.Sprintf("Analyze the following task and generate 3 specific, micro-level audit constraints (Rubrics) to verify its success. Output ONLY the list items, one per line:\n\nTask: %s", step.Task)

	// Use the spawner to execute a zero-shot generation call. We use the
	// VerifierModel specified for the step.
	resp, err := s.spawnAux(ctx, &SpawnRequest{
		TaskID:           graph.TaskID,
		StepID:           "rubric_" + step.ID,
		RoleID:           "auditor",
		SubmitterIsAdmin: graph.SubmitterIsAdmin, // inherit, do not default (2026-10-26)
		OwnerID:          graph.OwnerID,          // inherit, do not default (2026-10-27 OAUTH §8.1)
		Task:             prompt,
		ProviderOverride: step.VerifierProvider,
		ModelOverride:    step.VerifierModel,
		Isolation:        true,
	})
	if err != nil {
		return nil, err
	}

	content := ""
	if c, ok := resp.Output.Result["content"].(string); ok {
		content = c
	} else if r, ok := resp.Output.Result["raw"].(string); ok {
		content = r
	} else {
		// Fallback to json string representation
		content = fmt.Sprintf("%v", resp.Output.Result)
	}

	lines := strings.Split(content, "\n")
	var rubrics []string
	for _, l := range lines {
		l = strings.TrimSpace(l)
		if l != "" {
			rubrics = append(rubrics, l)
		}
	}
	return rubrics, nil
}
