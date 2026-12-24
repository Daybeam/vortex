package core

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"runtime/debug"
	"sort"
	"sync"
	"time"

	"github.com/daybeam/vortex/schemas"
)

func (s *DirectedEngine) runInterceptors(step *schemas.Step, output *SpawnResult) {
	if step.Metadata == nil || step.Metadata.Namespace == "" {
		return
	}
	s.logger.Log("EventInterceptorTriggered", "", step.ID, map[string]any{
		"namespace": step.Metadata.Namespace,
		"message":   "Processing metadata interceptor",
	})
}

// estimateJSONSize approximates the JSON byte length of a value without
// allocating a buffer (audit H-4: replaces json.Marshal in the per-step hot
// loop, which was allocating + traversing the value tree purely to compute
// len(bytes) for coordination-edge bookkeeping). Falls back to json.Marshal
// only for uncommon types, preserving correctness for edge cases.
func estimateJSONSize(v any) int64 {
	switch val := v.(type) {
	case nil:
		return 4 // "null"
	case string:
		return int64(len(val) + 2) // quotes
	case bool:
		if val {
			return 4 // "true"
		}
		return 5 // "false"
	case int:
		return int64(len(fmt.Sprintf("%d", val)))
	case int64:
		return int64(len(fmt.Sprintf("%d", val)))
	case float64:
		return int64(len(fmt.Sprintf("%v", val)))
	case map[string]any:
		size := int64(2) // {}
		first := true
		for k, vv := range val {
			if !first {
				size++ // comma
			}
			first = false
			size += int64(len(k) + 3) // "key":
			size += estimateJSONSize(vv)
		}
		return size
	case []any:
		size := int64(2) // []
		first := true
		for _, vv := range val {
			if !first {
				size++ // comma
			}
			first = false
			size += estimateJSONSize(vv)
		}
		return size
	default:
		// Fallback: marshal for unknown types (correctness over speed).
		if b, err := json.Marshal(val); err == nil {
			return int64(len(b))
		}
		return 0
	}
}

func (s *DirectedEngine) run(ctx context.Context, taskID string) {
	// L-7.3: per-task WG tracks all in-flight step goroutines so CancelTask/Clear
	// can wait for them to drain before proceeding.
	stepWG := s.getOrCreateStepWG(taskID)
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		s.Mu.RLock()
		graph := s.graphs[taskID]
		if graph == nil {
			s.Mu.RUnlock()
			return
		}
		graphStatus := graph.Status
		if graphStatus != schemas.GraphRunning && graphStatus != schemas.GraphBlocked {
			s.Mu.RUnlock()
			return
		}
		graphBlocked := graphStatus == schemas.GraphBlocked
		ready := graph.ReadySteps()
		s.Mu.RUnlock()

		if graphBlocked {
			// audit H-6: wait for a broadcast event instead of busy-wait polling.
			// The notify channel wakes instantly on state change; the 5s safety
			// timeout handles edge cases where Broadcast isn't called.
			// audit P-8-sibling: use NewTimer + Stop instead of time.After to avoid timer leak.
			notify := s.GetNotifyChan()
			timer := time.NewTimer(5 * time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-notify:
				timer.Stop()
			case <-timer.C:
			}
			continue
		}

		if len(ready) == 0 {
			s.Mu.RLock()
			isTerminal := graph.IsTerminal()
			pendingDecs := len(graph.PendingDecisions)
			s.Mu.RUnlock()
			if isTerminal && pendingDecs == 0 {
				s.finalize(graph)
				return
			}
			// If there are pending decisions, wait for resolution rather than
			// firing detectUpstreamInsufficient (which would create spurious
			// decisions for steps that are simply waiting for a decision to
			// unblock their upstream).
			if pendingDecs > 0 {
				notify := s.GetNotifyChan()
				timer := time.NewTimer(5 * time.Second)
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case <-notify:
					timer.Stop()
				case <-timer.C:
				}
				continue
			}
			// Smart Routing Decision Node (ADDED 2026-08-27):
			// No ready steps but graph not terminal means downstream steps
			// are blocked on failed/skipped upstream artifacts. Instead of
			// sleeping forever (the legacy behavior), detect the specific
			// upstream that's insufficient and emit a decision for the
			// caller to resolve (skip, rerun upstream, abort).
			insufficient := s.detectUpstreamInsufficient(graph)
			if insufficient != nil {
				s.addDecision(graph, insufficient.Step,
					schemas.DecisionUpstreamInsufficient,
					map[string]any{
						"step_id":     insufficient.Step.ID,
						"upstream":    insufficient.UpstreamIDs,
						"upstream_st": insufficient.UpstreamStatuses,
					},
					[]string{"skip", "abort"})
				s.persistGraph(graph)
				s.Broadcast()
				continue
			}
			// audit H-6: wait for broadcast event instead of 200ms busy-wait.
			// audit P-8-sibling: use NewTimer + Stop instead of time.After.
			notify := s.GetNotifyChan()
			timer := time.NewTimer(5 * time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-notify:
				timer.Stop()
			case <-timer.C:
			}
			continue
		}

		s.persistGraph(graph) // Checkpoint before starting ready steps

		// Phase 1: Sort by Effective Signal (descending)
		if s.SignalField != nil && len(ready) > 1 {
			signals := make([]float64, len(ready))
			for i, st := range ready {
				signals[i] = s.SignalField.GetEffectiveSignal(st.ID, 0.0)
			}
			sort.Slice(ready, func(i, j int) bool {
				return signals[i] > signals[j]
			})
		}

		// Phase 2: Concurrent Execution (FIXED 2026-08-16: Added Context-aware Wait)
		var wg sync.WaitGroup
		maxConcurrent := 10
		if s.registry != nil && s.registry.System.MaxConcurrentSteps > 0 {
			maxConcurrent = s.registry.System.MaxConcurrentSteps
		}
		sem := make(chan struct{}, maxConcurrent) // Configurable max concurrent steps per graph

		// audit H-1: hoist graph-status check out of the loop. Previously this
		// acquired s.Mu.RLock/RUnlock on EVERY iteration (N lock cycles per
		// scheduling tick), amplifying global mutex contention (C-1). The status
		// can only change via a writer holding Lock; if it transitions to
		// non-running mid-loop, the per-step ctx.Done() check (line 132) and
		// executeStep's context propagation handle graceful bailout.
		s.Mu.RLock()
		graphRunning := graph.Status == schemas.GraphRunning
		s.Mu.RUnlock()
		if !graphRunning {
			break
		}

		for _, step := range ready {
			wg.Add(1)
			stepWG.Add(1) // L-7.3: track per-task for CancelTask/Clear drain
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				wg.Done()
				stepWG.Done() // L-7.3: undo Add since we're not spawning
				// audit C-10: wait for in-flight goroutines with grace period before
				// returning, so previously launched steps can bail out cleanly.
				wd := make(chan struct{})
				// Wait-watcher, not a worker: it exits the instant wg reaches
				// zero, and wg reaches zero because every step goroutine below
				// carries `defer wg.Done()` and receives ctx. Same shape, and
				// same residual risk (a hung provider strands both), as
				// waitStepDrain in scheduler.go -- that is a provider-level
				// concern, deliberately not papered over here.
				go func() { wg.Wait(); close(wd) }()
				// audit P-8-sibling: use NewTimer+Stop to avoid time.After timer leak.
				drainTimer := time.NewTimer(5 * time.Second)
				defer drainTimer.Stop()
				select {
				case <-wd:
				case <-drainTimer.C:
				}
				return
			}
			go func(st *schemas.Step) {
				defer wg.Done()
				defer stepWG.Done() // L-7.3
				defer func() { <-sem }()
				defer func() {
					if r := recover(); r != nil {
						log.Printf("PANIC in executeStep %s: %v\n%s", st.ID, r, debug.Stack())
					}
				}()
				s.executeStep(ctx, graph, st)
			}(step)
		}

		// Use a channel to wait for WaitGroup in a non-blocking way
		waitDone := make(chan struct{})
		// Same wait-watcher shape as above: exits when wg drains, drains because
		// each step goroutine defers wg.Done() and is bound to ctx.
		go func() {
			wg.Wait()
			close(waitDone)
		}()

		select {
		case <-waitDone:
			// Normal completion
		case <-ctx.Done():
			// Context canceled (e.g. session timeout or shutdown).
			// Wait for in-flight step goroutines with a grace period so they
			// can bail out cleanly instead of orphaning (audit H3).
			// audit P-8-sibling: use NewTimer+Stop to avoid time.After timer leak.
			graceTimer := time.NewTimer(5 * time.Second)
			defer graceTimer.Stop()
			select {
			case <-waitDone:
			case <-graceTimer.C:
				// Grace period expired — steps hold a cancelled ctx and will
				// exit on their own; return to unblock the run loop.
			}
			return
		}
	}
}

// ─── Step Lookup (lazy reverse index) ─────────────────────────────────────

// findStepLocked looks up a step by stepID across all running graphs.
// It uses s.stepIndex (sync.Map) for O(1) lookup on cache hits; on miss,
// it falls back to O(N×M) scan and caches the result for future calls.
// Stale entries (graph evicted or step removed) are detected and cleaned.
// MUST be called with s.Mu held (Lock or RLock).
func (s *DirectedEngine) findStepLocked(stepID string) (*schemas.TaskGraph, *schemas.Step) {
	// Fast path: check stepIndex.
	if taskIDAny, ok := s.stepIndex.Load(stepID); ok {
		taskID := taskIDAny.(string)
		if graph, ok := s.graphs[taskID]; ok && graph.Status == schemas.GraphRunning {
			if step, ok := graph.Steps[stepID]; ok {
				return graph, step
			}
		}
		// Stale entry — graph evicted or step removed. Clean up.
		s.stepIndex.Delete(stepID)
	}
	// Slow path: O(N×M) scan.
	for _, g := range s.graphs {
		if g.Status != schemas.GraphRunning {
			continue
		}
		if step, ok := g.Steps[stepID]; ok {
			s.stepIndex.Store(stepID, g.TaskID)
			return g, step
		}
	}
	return nil, nil
}

// ─── Agent Pool Methods ───────────────────────────────────────────────────

func (s *DirectedEngine) GetAllReadySteps() []ReadyStepPair {
	return s.walker.GetAllReadySteps()
}

// ClaimStep performs a distributed lock check and marks a step as running.
// As of 2026-09-06, all step claiming is handled internally by
// DirectedEngine.run and executeStep; this method is exposed on the public
// interface but has no external callers. It remains for potential
// distributed task scheduling where multiple Orchestrator instances
// coordinate step ownership.
//
// Audit 2026-12-02: two-phase claim — taskStore.Claim() may involve I/O
// (SQLite), so it is executed outside the engine lock to avoid blocking
// all other engine operations. The step status is re-checked under lock
// after Claim returns, to handle concurrent state transitions.
func (s *DirectedEngine) ClaimStep(taskID, stepID string) bool {
	// Phase 1: under lock — find step, verify Pending, capture taskID.
	s.Mu.Lock()
	graph := s.graphs[taskID]
	if graph == nil || graph.Status != schemas.GraphRunning {
		s.Mu.Unlock()
		return false
	}
	step := graph.Steps[stepID]
	if step == nil || step.Status != schemas.StepPending {
		s.Mu.Unlock()
		return false
	}
	s.Mu.Unlock()

	// Phase 2: outside lock — distributed Claim (may involve I/O).
	ok, err := s.taskStore.Claim(s.lifecycleCtx, taskID, stepID)
	if err != nil {
		log.Printf("WARN: ClaimStep: distributed lock error for step %s in task %s: %v", stepID, taskID, err)
		return false
	}
	if !ok {
		return false
	}

	// Phase 3: under lock — re-check status and mark Running.
	s.Mu.Lock()
	defer s.Mu.Unlock()
	graph = s.graphs[taskID]
	if graph == nil || graph.Status != schemas.GraphRunning {
		return false
	}
	step = graph.Steps[stepID]
	if step == nil || step.Status != schemas.StepPending {
		// Another path transitioned this step; the distributed claim is
		// stale but harmless — ClearTask will clean it up.
		return false
	}
	step.Status = schemas.StepRunning
	return true
}

// HandleSwarmOutput processes a result submitted by a remote swarm worker.
func (s *DirectedEngine) HandleSwarmOutput(taskID, stepID string, output *schemas.SubagentOutput) {
	// audit L-1.7: combine graph + step lookup into a single Lock section to
	// prevent TOCTOU (graph could be evicted between the two lock acquisitions).
	s.Mu.Lock()
	graph := s.graphs[taskID]
	if graph == nil {
		s.Mu.Unlock()
		return
	}
	step, ok := graph.Steps[stepID]
	s.Mu.Unlock()

	if !ok {
		return
	}

	// Convert schemas.SubagentOutput to core.SpawnResult (internal type)
	res := &SpawnResult{
		Output: *output,
		Ref:    fmt.Sprintf("%s:%s", taskID, stepID),
	}

	s.handleOutput(graph, step, res)
}

// ClaimTask atomically claims a step for a swarm worker. It uses a two-phase
// claim: the step is found and verified Pending under lock, the distributed
// Claim (which may involve I/O) runs outside the lock, then the step status
// is re-checked and set to Running under lock.
//
// Audit 2026-12-02: previously taskStore.Claim() was called while holding
// s.Mu.Lock(), blocking all engine operations during I/O. The error from
// Claim was also silently discarded, masking system faults as "already claimed".
func (s *DirectedEngine) ClaimTask(stepID string) bool {
	// Phase 1: under lock — find the step across all running graphs.
	s.Mu.Lock()
	targetGraph, step := s.findStepLocked(stepID)
	if targetGraph == nil || step == nil {
		s.Mu.Unlock()
		return false
	}
	if step.Status != schemas.StepPending {
		s.Mu.Unlock()
		return false
	}
	taskID := targetGraph.TaskID
	s.Mu.Unlock()

	// Phase 2: outside lock — distributed Claim (may involve I/O).
	ok, err := s.taskStore.Claim(s.lifecycleCtx, taskID, stepID)
	if err != nil {
		log.Printf("WARN: ClaimTask: distributed lock error for step %s in task %s: %v", stepID, taskID, err)
		return false
	}
	if !ok {
		return false
	}

	// Phase 3: under lock — re-check and mark Running.
	s.Mu.Lock()
	defer s.Mu.Unlock()
	targetGraph, step = s.findStepLocked(stepID)
	if targetGraph == nil || step == nil {
		return false
	}
	if step.Status != schemas.StepPending {
		// Another path (e.g. executeStep) already transitioned this step.
		// The distributed claim is stale but harmless — ClearTask cleans it up.
		return false
	}
	step.Status = schemas.StepRunning
	return true
}

func (s *DirectedEngine) ReleaseTask(stepID string) {
	s.Mu.Lock()
	defer s.Mu.Unlock()

	_, step := s.findStepLocked(stepID)
	if step != nil && step.Status == schemas.StepRunning {
		step.Status = schemas.StepPending
	}
}

func (s *DirectedEngine) ExecuteTask(ctx context.Context, stepID string) (*schemas.SubagentOutput, error) {
	// audit L-4.1: lookup both graph and step under RLock with nil check.
	// Previously, step was dereferenced after RUnlock without ok check,
	// risking nil dereference and concurrent map access.
	s.Mu.RLock()
	targetGraph, step := s.findStepLocked(stepID)
	s.Mu.RUnlock()

	if targetGraph == nil || step == nil {
		return nil, fmt.Errorf("task step %s not found", stepID)
	}

	// Delegate to the internal execution logic
	s.executeStep(ctx, targetGraph, step)

	// Retrieve result from store
	res, err := s.taskStore.Get(ctx, targetGraph.TaskID, stepID)
	if err != nil {
		return nil, err
	}

	// Convert StepResult to SubagentOutput for the provider
	data := make(map[string]any)
	if res.Data != nil {
		if m, ok := res.Data.(map[string]any); ok {
			data = m
		} else {
			data = map[string]any{"raw": res.Data}
		}
	}
	output := schemas.SubagentOutput{
		Status:         schemas.StatusOK,
		Confidence:     res.Confidence,
		Result:         data,
		MissingContext: res.MissingContext,
		Capability:     res.Capability,
	}

	return &output, nil
}

// ReadyStepPair binds a graph and its ready step.

// ReadyStepPair binds a graph and its ready step.
type ReadyStepPair struct {
	Graph *schemas.TaskGraph
	Step  *schemas.Step
}
