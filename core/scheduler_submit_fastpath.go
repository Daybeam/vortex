package core

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/daybeam/vortex/core/obs"
	"github.com/daybeam/vortex/pkg/observability"
	"github.com/daybeam/vortex/pkg/sessionbudget"
	"github.com/daybeam/vortex/schemas"
	"github.com/daybeam/vortex/store"
)

// submitFastPath is the single-step submission mode: one step, no DependsOn,
// and plan review off. It builds a one-node TaskGraph anyway (so GetStatus and
// WaitTask can see the task), then spawns directly instead of running the DAG
// walker.
//
// It reports handled=false when the submission is not eligible, so the caller
// falls through to the multi-step path. Keeping the mode whole, rather than
// interleaving it with the DAG branch, is what makes the audit/auto-refine loop
// at the end readable: that loop only ever applies to this mode.
//
// Split out of SubmitWithSessionIR (file/function size ratchet).
func (s *DirectedEngine) submitFastPath(inputs []schemas.StepInput, requireReview bool, sessionID, workspaceRoot string, timeoutSecs int, tokenBudget int64, ownerID string) (string, bool) {
	if len(inputs) != 1 {
		return "", false
	}
	inp := inputs[0]
	if !requireReview && len(inp.DependsOn) == 0 {
		taskID := schemas.NewTaskID()
		traceID := observability.NewTraceID()
		stepID := inp.ID
		if stepID == "" {
			stepID = fmt.Sprintf("step_%s", uuid.New().String()[:6])
		}

		ctx := observability.ContextWithTrace(s.lifecycleCtx, traceID, observability.NewSpanID()) // audit P-MED-4: derive from lifecycleCtx so Stop() cancels

		s.logger.LogCtx(ctx, "smart_route", taskID, stepID, map[string]any{
			"task":        inp.Task,
			"role":        inp.RoleID,
			"mcp_count":   len(inp.AdditionalMCPs),
			"skill_count": len(inp.AdditionalSkills),
		})

		// Register a minimal TaskGraph so GetStatus/WaitTask can observe
		// this task. Without this, the fast-path returned a task_id that
		// was completely invisible to GetStatus (always "not found"),
		// causing silent-failure from the caller's perspective.
		step := &schemas.Step{
			ID:                  stepID,
			RoleID:              inp.RoleID,
			Task:                inp.Task,
			Status:              schemas.StepPending,
			AdditionalSkills:    inp.AdditionalSkills,
			AdditionalMCPs:      inp.AdditionalMCPs,
			ContextRefs:         inp.ContextRefs,
			Deliver:             inp.Deliver,
			Delivery:            inp.Delivery,
			MaxTurnsCap:         inp.MaxTurnsCap,
			ExitCriteria:        inp.ExitCriteria,
			DeterministicChecks: inp.DeterministicChecks,
			VerifierModel:       inp.VerifierModel,
			RequireAudit:        inp.RequireAudit,
			MaxAutoRefine:       inp.MaxAutoRefine,
			EnableDebate:        inp.EnableDebate,
			MaxDebateRounds:     inp.MaxDebateRounds,
			EnableStepPlan:      inp.EnableStepPlan,
			SpawnDepth:          inp.SpawnDepth,
			MaxSpawnDepth:       inp.MaxSpawnDepth,
			AutoRefineCount:     0,
			LastWorkedOn:        time.Now(),
			InputDir:            inp.InputDir,
			// D3 §10.2: copy these so overlay merge fires for single-step tasks.
			MergeStrategy: inp.MergeStrategy,
			TargetKey:     inp.TargetKey,
			// ContextPolicy (§三): must propagate so single-step tasks respect
			// "labeled"/"isolated" modes. Without this, fast-path silently drops
			// the policy and upstream context always flows as "standard".
			ContextPolicy: inp.ContextPolicy,
			SideEffect:    inp.SideEffect,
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

		graph := &schemas.TaskGraph{
			TaskID:    taskID,
			TraceID:   traceID,
			ProjectID: defaultProjectID(inp.ProjectID),
			Steps:     map[string]*schemas.Step{stepID: step},
			Status:    schemas.GraphRunning, SubmitterIsAdmin: inp.SubmitterIsAdmin,
			PendingDecisions: []*schemas.Decision{},
			OutputFiles:      []schemas.OutputFile{},
			CreatedAt:        time.Now(),
			ContextTree:      map[string]*schemas.ContextNode{},
			SessionRoles:     map[string]any{},
			SessionSkills:    map[string]any{},
			GlobalWorkspace:  map[string]any{},
			IsSmartRouted:    true,
			FastPath:         true,
			SessionID:        sessionID,
			OwnerID:          ownerID,
			WorkspaceRoot:    workspaceRoot,
			Delivery:         firstScheduleDelivery(inputs),
			TimeoutSecs:      timeoutSecs,
			TokenBudget:      tokenBudget,
		}
		graph.ContextTree["root"] = &schemas.ContextNode{
			ID:     "root",
			Intent: inp.Task,
			Status: schemas.NodeActive,
		}
		graph.CurrentNodeID = "root"

		// Task-Local Closure: snapshot JIT tools so TTL expiry mid-task
		// doesn't cause "tool not found". See
		// docs/completed/2026-09-15/TASK_LOCAL_CLOSURE_AND_FALLBACK_DESIGN.md §2.1.
		if s.jit != nil {
			graph.LocalMCPs = s.jit.SnapshotJITTools(inp.AdditionalMCPs)
		}

		// Input Seeding: copy declared input directories into task workspace.
		if err := s.seedTaskInputs(graph, s.outputBase); err != nil {
			s.logger.Log("EventInputSeedError", graph.TaskID, "", map[string]any{"error": err.Error()})
		}

		s.resolveGraphVerifiers(graph)

		s.Mu.Lock()
		s.graphs[taskID] = graph
		// audit C2: derive from lifecycleCtx so Stop() cancels tasks.
		// audit P-MED-4: apply timeoutSecs if configured to prevent indefinite hang.
		var taskCancel context.CancelFunc
		if timeoutSecs > 0 {
			ctx, taskCancel = context.WithTimeout(s.lifecycleCtx, time.Duration(timeoutSecs)*time.Second)
		} else {
			ctx, taskCancel = context.WithCancel(s.lifecycleCtx)
		}
		s.cancelFuncs[taskID] = taskCancel
		s.doneChans[taskID] = make(chan struct{})

		// D5 P1b (DELEGATION_HANDOVER_REDESIGN.md §4.5): in delegation mode
		// with planner-first enabled, delegate the PLANNER's prompt to the
		// host instead of skipping the planner (P1a) or running it locally.
		// The host produces a plan; FulfillStep injects it via surgery.
		planDelegated := false
		if s.registry != nil && s.registry.System.DelegationMode && s.registry.System.EnablePlannerFirst {
			step.Status = schemas.StepBlocked
			planPrompt := buildPlanDelegationPrompt(inp.Task, inp.RoleID)
			graph.PendingDecisions = append(graph.PendingDecisions, &schemas.Decision{
				ID:     schemas.NewDecisionID(),
				StepID: stepID,
				Type:   schemas.DecisionDelegationRequired,
				Context: map[string]any{
					"kind":    DelegationKindPlan,
					"prompt":  planPrompt,
					"role_id": inp.RoleID,
				},
				Options: []string{"fulfill", "skip", "abort"},
			})
			planDelegated = true
		}

		s.Mu.Unlock()

		// Charge this step's requests to the conversation's shared pool (§P2).
		// A single-step task skips buildStepSpawnRequest, which is where the DAG path
		// attaches the ledger — so before this line a chat-delegated task
		// (delegate_to_orchestrator always submits one step) charged NOTHING: the
		// ledger read chat_harness:17 role_step:0 while the proxy attributed
		// role_step:44 (wres-p2-on-r1, M4b gap=44). No session means no ledger
		// (sessionbudget.For is a miss), so tasks submitted outside chat are unchanged.
		if l, ok := sessionbudget.For(sessionID); ok {
			ctx = sessionbudget.With(ctx, l, false, sessionbudget.RoleStep)
		}

		s.persistGraph(graph) // Re-enabled: needed for task visibility after restart (loadGraphs)
		s.pinBaseline(taskID, inputs)
		s.Broadcast()

		if planDelegated {
			// The step is blocked waiting for the host's plan. Don't spawn.
			s.logger.Log("plan_delegation_created", taskID, stepID, map[string]any{
				"kind": DelegationKindPlan,
			})
			return taskID, true
		}

		hub := NewContextHub(s.registry, graph, s.expStore)

		spawnReq := &SpawnRequest{
			TaskID:                   taskID,
			StepID:                   stepID,
			TraceID:                  traceID,
			RoleID:                   inp.RoleID,
			Task:                     inp.Task,
			AdditionalSkills:         inp.AdditionalSkills,
			AdditionalMCPs:           inp.AdditionalMCPs,
			AdditionalToolAllowlists: inp.AdditionalToolAllowlists,
			ContextRefs:              inp.ContextRefs,
			ProviderOverride:         inp.ProviderOverride,
			RoutingMode:              inp.RoutingMode,
			CompressionHint:          inp.CompressionHint,
			SessionRoot:              workspaceRoot,
			Hub:                      hub,
			Isolation:                inp.Isolation,
			EnableStepPlan:           inp.EnableStepPlan,
			MaxTurnsCap:              inp.MaxTurnsCap,
		}

		// Execute asynchronously — same fire-and-forget semantics as
		// standard task submission so caller's API contract (returns
		// taskID, executes in background) is preserved.
		// On completion, update graph status + close doneChans so
		// WaitTask/GetStatus return the real result.
		s.goBackground(func() { // audit C1: use goBackground so Stop()'s bgWg.Wait() drains this
			var finalResult *SpawnResult
			var finalErr error

			// ── FastPath Short-Circuit (ADDED 2026-09-13) ──────────────────
			// If the step has a deterministic OutputContract (Path + schema),
			// try FastPathEngine first — zero LLM overhead. On success, skip
			// the Spawn + refine loop entirely. On failure, fall back to Spawn.
			fastPathHit := false
			if isDeterministicContract(inp) {
				if fpResult, fpErr := s.tryFastPath(ctx, inp, taskID, stepID); fpErr == nil {
					finalResult = fpResult
					finalErr = nil
					fastPathHit = true
					observability.GetGlobalMetrics().Inc("orchestrator.fast_path.hits", 1)
					s.logger.Log("EventFastPathHit", taskID, stepID, map[string]any{
						"path": inp.OutputContract.Path,
					})
				} else {
					observability.GetGlobalMetrics().Inc("orchestrator.fast_path.misses", 1)
					s.logger.Log("EventFastPathFallback", taskID, stepID, map[string]any{"err": fpErr.Error()})
				}
			}

			if !fastPathHit {
				// ADDED (2026-09-07): Auto-Refine loop. When a step declares
				// exit_criteria and fails the audit, we re-spawn it with the audit
				// feedback injected as AdditionalPromptContext, up to MaxAutoRefine
				// times. This makes exit_criteria genuinely enforceable in the
				// single-step / smart_route path.
				for {
					result, err := s.spawner.Spawn(ctx, spawnReq)
					s.recordSpawnUsage(taskID, step, result)
					if result == nil {
						s.recordSpawnErrorUsage(taskID, step, err)
					}
					finalResult = result
					finalErr = err

					s.Mu.Lock()
					cancelled := graph.Status == schemas.GraphCancelled
					s.Mu.Unlock()
					if cancelled {
						break
					}

					// Audit gate. Runs when the step completed OK and either declared
					// exit criteria or requested audit (O47 P1 FIX: require_audit=true
					// must trigger the gate even when ExitCriteria is empty).
					// O66: condition extracted to auditGateNeeded — shared with the
					// DAG path so verification fields cannot drift between sites.
					if err == nil && result != nil &&
						auditGateNeeded(step) &&
						(result.Output.Status == schemas.StatusOK || result.Output.Status == schemas.StatusPartial) {
						if ok, reason, failType := s.verifyExitCriteria(ctx, graph, step, result); !ok {
							if step.AutoRefineCount < step.MaxAutoRefine {
								s.Mu.Lock() // audit C-3: protect field writes — persistGraph reads under RLock.
								if graph.Status == schemas.GraphCancelled {
									s.Mu.Unlock()
									break
								}
								step.AutoRefineCount++
								step.LastError = store.SanitizeError(fmt.Sprintf("[%s] Exit criteria not met: %s. Refining...", failType, reason))
								s.Mu.Unlock()
								s.logger.Log("EventStepRetrying", graph.TaskID, step.ID, map[string]any{
									"reason": "exit_criteria_fail", "details": reason,
									"refine_attempt": step.AutoRefineCount, "fail_type": failType,
								})
								// ── AntiPattern Injection (Module 2, Two-Tier Design) ──────────
								// Query the AntiPatternStore for historical precedents matching
								// this step's domain + the specific rejection reason, and inject
								// them as a [PREVIOUS FAILURE ANTI-PATTERN] block. This gives the
								// weak model curated "error-book" guidance on retry, reducing its
								// secondary error rate. See core/antipattern_injection.go.
								antiPatternBlock := s.buildAntiPatternGuidance(step.Task, reason)
								if antiPatternBlock != "" {
									s.logger.Log("EventAntiPatternInjected", graph.TaskID, step.ID, map[string]any{
										"refine_attempt": step.AutoRefineCount,
										"source":         "antipattern_store",
									})
								}
								// Compose the full recovery prompt: prior context + rejection +
								// anti-pattern guidance. Single composition point keeps the
								// retry-prompt shape consistent and testable.
								spawnReq.AdditionalPromptContext = composeRecoveryPrompt(
									spawnReq.AdditionalPromptContext, reason, antiPatternBlock,
								)
								continue // re-spawn with recovery context
							}
							// Refine budget exhausted → mark failed (audit rejected).
							// Race fix: protect step/graph status with Mu.
							s.Mu.Lock()
							if graph.Status == schemas.GraphCancelled {
								s.Mu.Unlock()
								break
							}
							step.Status = schemas.StepFailed
							step.LastError = store.SanitizeError(fmt.Sprintf("exit_criteria failed after %d refine attempts: %s", step.AutoRefineCount, reason))
							graph.Status = schemas.GraphFailed
							s.Mu.Unlock()
							break
						}
						// Audit passed → fall through to success path below.
					}
					break // success or non-audit failure → stop retrying
				}
			}

			s.Mu.Lock()
			if graph.Status == schemas.GraphCancelled {
				s.Mu.Unlock()
				s.persistGraph(graph)
				s.broadcastDone(taskID)
				return
			}
			delegationBlocked := false
			approvalBlocked := false
			authBlocked := false
			completedOK := false
			if finalErr != nil {
				step.Status = schemas.StepFailed
				step.LastError = finalErr.Error()
				graph.Status = schemas.GraphFailed
			} else if finalResult != nil {
				conf := finalResult.Output.Confidence
				step.Confidence = &conf
				// Subagent standard (2026-10-23): the single-step fast path used
				// to collapse every non-delegation status to StepOK, so a
				// subagent reporting partial/failed was reported to the caller
				// as a SUCCESS ("I couldn't finish" → completed). That diverged
				// from the walker (scheduler_decision.go routes non-ok to
				// handleStepFailure) and from how real orchestrator-worker systems
				// treat a worker result: partial/failed is NOT done — Anthropic's
				// Research verifies subagent findings in a separate pass before
				// merging. Route by the subagent's actual status.
				status := finalResult.Output.Status
				// Exception: a ParseOutput fallback is a FORMAT failure, not the
				// model declaring incompleteness. A plain-text answer to a simple
				// task is legitimate, and routing it to a decision the caller
				// cannot act on would regress the pinned single-step behavior
				// (TestSubmit_SingleStepPublishesTerminalEvent, §3). Keep it on the
				// completion path.
				if status == schemas.StatusPartial && isParseFallback(finalResult.Output) {
					status = schemas.StatusOK
				}
				switch status {
				case schemas.StatusApprovalRequired:
					step.Status = schemas.StepBlocked
					approvalBlocked = true
				case schemas.StatusDelegationRequired:
					step.Status = schemas.StepBlocked
					delegationBlocked = true
				case schemas.StatusAuthRequired:
					// Interactive stdin: suspend for a human terminal takeover.
					step.Status = schemas.StepBlocked
					authBlocked = true
				case schemas.StatusOK:
					step.ResultRef = finalResult.Ref
					step.StatesVisited = finalResult.StatesVisited // PGPO (ADDED 2026-09-08)
					if step.Status != schemas.StepFailed {
						if step.Status != schemas.StepOK {
							step.Status = schemas.StepOK
						}
						graph.Status = schemas.GraphCompleted
						completedOK = true
					}
				case schemas.StatusPartial:
					// Partial is not success — but the fast path is loop-less: it
					// never starts run() (startGraphExecutor is multi-step only),
					// so raising a decision here deadlocks. The decision's
					// Broadcast() has no consumer and the task stays "running"
					// until the harness budget timer expires (PREREG-C5DD §7.2).
					// Honest terminal instead: preserve StepPartial + the artifact
					// (ResultRef) so the caller can inspect what was produced, mark
					// the graph failed (partial ≠ success), and fall through to the
					// terminal-publish block. The caller decides at the call
					// boundary — the react/loop model, not a suspended decision.
					step.ResultRef = finalResult.Ref
					step.StatesVisited = finalResult.StatesVisited
					step.Status = schemas.StepPartial
					graph.Status = schemas.GraphFailed
				default:
					// failed / capability_required / approval_required / unknown:
					// the subagent did not succeed. Terminal failure so the task
					// never reports "completed" on a non-ok result.
					step.ResultRef = finalResult.Ref
					step.StatesVisited = finalResult.StatesVisited
					step.Status = schemas.StepFailed
					step.LastError = store.SanitizeError("step returned status " + string(finalResult.Output.Status))
					graph.Status = schemas.GraphFailed
				}
			} else {
				step.Status = schemas.StepFailed
				step.LastError = "spawn returned nil result"
				graph.Status = schemas.GraphFailed
			}
			s.Mu.Unlock()

			if completedOK {
				s.handleStepSuccess(graph, step, finalResult)
			}

			if delegationBlocked {
				s.addDecision(graph, step, schemas.DecisionDelegationRequired, map[string]any{
					"kind":    DelegationKindExternalSubagent,
					"prompt":  finalResult.Output.Result,
					"role_id": step.RoleID,
				}, []string{"fulfill", "skip", "abort"})
				s.Broadcast()
				// C5DD (2026-10-29): this fast path never called startGraphExecutor,
				// so there is no run() loop to receive the Broadcast above. SubmitDecision
				// flips the step back to StepPending and only broadcasts: with nothing
				// waiting, that retry is never dispatched and the task sits in `running`
				// forever (the aw20 stall). Starting the executor is safe here because
				// ReadySteps() only returns StepPending steps -- s1 is StepPartial and a
				// decision is pending, so run() parks on the notify channel and wakes when
				// the answer arrives.
				s.startGraphExecutor(ctx, taskID)
				return
			}
			if approvalBlocked {
				s.emitApprovalDecision(graph, step, &finalResult.Output)
				s.Broadcast()
				s.startGraphExecutor(ctx, taskID)
				return
			}
			if authBlocked {
				// Auth-required takeover is not part of open-core; nothing to
				// emit. Broadcast and let the executor resume.
				s.Broadcast()
				// Same reason as delegationBlocked/approvalBlocked: this fast
				// path never started run(), so start it for the retry.
				s.startGraphExecutor(ctx, taskID)
				return
			}
			s.persistGraph(graph)
			s.broadcastDone(taskID) // safe close under Mu with double-close guard
			// §3 fix: publish terminal event for single-step fast-path tasks.
			// Without this, webhook/callback subscribers never hear about these
			// tasks (the common case). See docs/completed/2026-10-06/TASK_WEBHOOK_CALLBACK_DESIGN.md §3.
			s.Mu.Lock()
			conf := graph.ComputeConfidence()
			status := graph.Status
			s.Mu.Unlock()
			if status == schemas.GraphFailed {
				s.publishEvent(taskID, "", obs.EventTaskFailed, map[string]any{"confidence": conf})
			} else if status == schemas.GraphCompleted {
				s.publishEvent(taskID, "", obs.EventTaskCompleted, map[string]any{"confidence": conf})
			}
			s.Broadcast()
		}) // audit C1: goBackground closing

		return taskID, true
	}

	return "", false
}
