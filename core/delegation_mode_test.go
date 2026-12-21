package core

import (
	"context"
	"fmt"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/daybeam/vortex/config"
	"github.com/daybeam/vortex/core/obs"
	"github.com/daybeam/vortex/pkg/testwait"
	"github.com/daybeam/vortex/providers"
	"github.com/daybeam/vortex/schemas"
	"github.com/daybeam/vortex/store"
)

// mkdirTemp creates a temp directory and registers a best-effort cleanup that
// ignores errors. We deliberately avoid t.TempDir() for engine directories
// because the engine's background goroutines (asset sentry, step runners) write
// to them asynchronously; t.TempDir()'s RemoveAll fails the test on Windows if
// the directory is not empty at cleanup time. Best-effort cleanup avoids that
// flaky failure while still reclaiming space in the common case.
func mkdirTemp(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "delegtest-*")
	if err != nil {
		t.Fatalf("MkdirTemp failed: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func TestDelegationMode_SingleStepTask(t *testing.T) {
	providers.ClearCache()
	t.Cleanup(providers.ClearCache)

	reg := &config.Registry{
		DefaultProvider: "nonexistent",
		Providers:       make(map[string]*config.ProviderConfig),
		Roles: map[string]*config.Role{
			"worker": {
				ID:             "worker",
				BaseCapability: "text",
			},
		},
		System: config.SystemSettings{
			ConfidenceThreshold: 0.7,
			DelegationMode:      true,
		},
	}

	logDir := mkdirTemp(t)
	outDir := mkdirTemp(t)
	logger := mustNewLogger(t, logDir, &config.SystemSettings{})

	backend := &mockBackend{data: make(map[string][]byte)}
	ts := store.NewTaskStore(backend)
	expStore := mustNewExperienceStore(t, mkdirTemp(t), ts, &reg.System, nil, nil)

	engine := NewDirectedEngine(reg, ts, expStore, nil, logger, nil, outDir, outDir, nil)
	defer engine.Stop()

	taskID, err := engine.Submit([]schemas.StepInput{
		{ID: "step_1", RoleID: "worker", Task: "Think for me"},
	})
	if err != nil {
		t.Fatalf("Submit failed: %v", err)
	}

	graph := waitForBlocked(t, engine, taskID)

	// Regression for ENGINE_EVAL_VALIDATION_PLAN-2026-11-27.md §F1: the
	// smart-route fulfill path used to mark the graph complete without publishing
	// task_completed, so real chat callbacks and completion wakes never ran.
	var terminalEvents atomic.Int32
	unsub := obs.DefaultBus.SubscribeWithCancel(string(obs.EventTaskCompleted), func(ev obs.AgentEvent) error {
		if ev.TaskID == taskID {
			terminalEvents.Add(1)
		}
		return nil
	})
	t.Cleanup(unsub)

	engine.Mu.RLock()
	if len(graph.PendingDecisions) == 0 {
		engine.Mu.RUnlock()
		t.Fatalf("expected pending decision (step-level blocking), got none")
	}
	if !graph.IsSmartRouted {
		engine.Mu.RUnlock()
		t.Errorf("expected smart-routed graph")
	}
	dec := graph.PendingDecisions[0]
	engine.Mu.RUnlock()
	if dec.Type != schemas.DecisionDelegationRequired {
		t.Errorf("expected delegation decision, got %v", dec.Type)
	}

	prompt, _ := dec.Context["prompt"].(map[string]any)
	if prompt == nil {
		t.Fatalf("expected prompt in decision context")
	}
	if _, ok := prompt["system_prompt"]; !ok {
		t.Errorf("expected system_prompt in delegation prompt")
	}
	if _, ok := prompt["user_prompt"]; !ok {
		t.Errorf("expected user_prompt in delegation prompt")
	}

	fulfillment := `{
		"status": "ok",
		"confidence": 0.9,
		"result": {"answer": "I have thought for you"},
		"capability": "text"
	}`
	err = engine.FulfillStep(taskID, dec.ID, fulfillment)
	if err != nil {
		t.Fatalf("FulfillStep failed: %v", err)
	}

	waitForCompleted(t, engine, taskID)
	if got := terminalEvents.Load(); got != 1 {
		t.Fatalf("smart-route fulfillment terminal events = %d, want exactly 1", got)
	}

	finalStatus, _ := engine.GraphStatus(taskID)
	if finalStatus != schemas.GraphCompleted {
		t.Errorf("expected graph completed, got %v", finalStatus)
	}

	res, _ := ts.Get(context.Background(), taskID, "step_1")
	if res == nil {
		t.Fatalf("expected result in task store")
	}
	data, ok := res.Data.(map[string]any)
	if !ok {
		t.Fatalf("expected map result, got %T", res.Data)
	}
	if data["answer"] != "I have thought for you" {
		t.Errorf("unexpected result: %v", data)
	}
}

func TestDelegationMode_MultiStepTask(t *testing.T) {
	providers.ClearCache()
	t.Cleanup(providers.ClearCache)

	reg := &config.Registry{
		DefaultProvider: "nonexistent",
		Providers:       make(map[string]*config.ProviderConfig),
		Roles: map[string]*config.Role{
			"worker": {
				ID:             "worker",
				BaseCapability: "text",
			},
		},
		System: config.SystemSettings{
			ConfidenceThreshold: 0.7,
			DelegationMode:      true,
		},
	}

	logDir := t.TempDir()
	outDir := t.TempDir()
	logger := mustNewLogger(t, logDir, &config.SystemSettings{})

	backend := &mockBackend{data: make(map[string][]byte)}
	ts := store.NewTaskStore(backend)
	expStore := mustNewExperienceStore(t, t.TempDir(), ts, &reg.System, nil, nil)

	engine := NewDirectedEngine(reg, ts, expStore, nil, logger, nil, outDir, outDir, nil)
	defer engine.Stop()

	taskID, err := engine.Submit([]schemas.StepInput{
		{ID: "step_1", RoleID: "worker", Task: "First step"},
		{ID: "step_2", RoleID: "worker", Task: "Second step", DependsOn: []string{"step_1"}},
	})
	if err != nil {
		t.Fatalf("Submit failed: %v", err)
	}

	graph := waitForBlocked(t, engine, taskID)

	engine.Mu.RLock()
	if len(graph.PendingDecisions) == 0 {
		engine.Mu.RUnlock()
		t.Fatalf("expected pending decision (step-level blocking), got none")
	}
	dec := graph.PendingDecisions[0]
	engine.Mu.RUnlock()
	if dec.Type != schemas.DecisionDelegationRequired {
		t.Errorf("expected delegation decision, got %v", dec.Type)
	}

	fulfillment := `{
		"status": "ok",
		"confidence": 0.9,
		"result": {"answer": "first done"},
		"capability": "text"
	}`
	err = engine.FulfillStep(taskID, dec.ID, fulfillment)
	if err != nil {
		t.Fatalf("FulfillStep failed: %v", err)
	}

	graph = waitForBlocked(t, engine, taskID)

	engine.Mu.RLock()
	noPending := graph == nil || len(graph.PendingDecisions) == 0
	var dec2 *schemas.Decision
	if !noPending {
		dec2 = graph.PendingDecisions[0]
	}
	engine.Mu.RUnlock()
	if noPending {
		t.Fatalf("expected second delegation decision after fulfilling first")
	}
	if dec2.Type != schemas.DecisionDelegationRequired {
		t.Errorf("expected second delegation decision, got %v", dec2.Type)
	}
}

// ─── Helpers ──────────────────────────────────────────────────────────────

// newDelegationEngine builds a DirectedEngine with DelegationMode enabled and a
// single "worker" role. No real providers are configured, so every step blocks
// on a DecisionDelegationRequired instead of calling an LLM — this is what lets
// the suite exercise the full orchestration path without hitting 429s.
func newDelegationEngine(t *testing.T) (*DirectedEngine, *config.Registry) {
	t.Helper()
	providers.ClearCache()
	t.Cleanup(providers.ClearCache)

	reg := &config.Registry{
		DefaultProvider: "nonexistent",
		Providers:       make(map[string]*config.ProviderConfig),
		Roles: map[string]*config.Role{
			"worker": {
				ID:             "worker",
				BaseCapability: "text",
			},
		},
		System: config.SystemSettings{
			ConfidenceThreshold: 0.7,
			DelegationMode:      true,
		},
	}

	logDir := mkdirTemp(t)
	outDir := mkdirTemp(t)
	logger := mustNewLogger(t, logDir, &config.SystemSettings{})

	backend := &mockBackend{data: make(map[string][]byte)}
	ts := store.NewTaskStore(backend)
	expStore := mustNewExperienceStore(t, mkdirTemp(t), ts, &reg.System, nil, nil)

	engine := NewDirectedEngine(reg, ts, expStore, nil, logger, nil, outDir, outDir, nil)
	t.Cleanup(func() { engine.Stop() })
	return engine, reg
}

// waitForBlocked waits until the graph has at least one pending decision
// (step-level blocking), or fails the test after a timeout.
func waitForBlocked(t *testing.T, engine *DirectedEngine, taskID string) *schemas.TaskGraph {
	t.Helper()
	g := testwait.Value(t, 5*time.Second, func() (*schemas.TaskGraph, bool) {
		if engine.PendingDecisionCount(taskID) > 0 {
			if g := engine.GetTaskGraph(taskID); g != nil {
				return g, true
			}
		}
		return nil, false
	}, "graph blocked with a pending decision")
	if g == nil {
		t.Fatalf("graph %q not found", taskID)
	}
	return g
}

// waitForCompleted waits until the graph reaches GraphCompleted, or fails the
// test after a 5 s timeout.
func waitForCompleted(t *testing.T, engine *DirectedEngine, taskID string) {
	t.Helper()
	if !testwait.ForOK(5*time.Second, func() bool {
		status, ok := engine.GraphStatus(taskID)
		return ok && status == schemas.GraphCompleted
	}) {
		status, _ := engine.GraphStatus(taskID)
		t.Fatalf("expected graph completed, got status=%v", status)
	}
}

// driveDelegations fulfils pending delegation decisions until the graph
// completes, returning the step ids it fulfilled in order. Each iteration waits
// for the next decision to surface (bounded) rather than sleeping a fixed
// amount, so both fast and slow machines converge at their own pace.
func driveDelegations(t *testing.T, engine *DirectedEngine, taskID string, budget int) []string {
	t.Helper()
	seen := []string{}
	for len(seen) < budget {
		dec := testwait.Value(t, 5*time.Second, func() (*schemas.Decision, bool) {
			if d := engine.FirstPendingDecision(taskID); d != nil {
				return d, true
			}
			status, ok := engine.GraphStatus(taskID)
			return nil, ok && status == schemas.GraphCompleted
		}, "next delegation decision")
		if dec == nil {
			break // graph completed
		}
		seen = append(seen, dec.StepID)
		fulfillment := `{"status":"ok","confidence":0.9,"result":{"answer":"done"},"capability":"text"}`
		if err := engine.FulfillStep(taskID, dec.ID, fulfillment); err != nil {
			t.Fatalf("FulfillStep failed at %s: %v", dec.StepID, err)
		}
	}
	// The last fulfilment finalizes the graph asynchronously; give it a bounded
	// window so callers can assert on GraphCompleted without a fixed sleep.
	testwait.ForOK(5*time.Second, func() bool {
		status, ok := engine.GraphStatus(taskID)
		return ok && status == schemas.GraphCompleted
	})
	return seen
}

// fulfillDelegation fulfils the first pending delegation decision with the given
// result payload and waits for the graph to settle.
func fulfillDelegation(t *testing.T, engine *DirectedEngine, taskID, answer string) {
	t.Helper()
	if !engine.TaskKnown(taskID) {
		t.Fatalf("task %q not found — graph was never registered or was evicted", taskID)
	}
	dec := engine.FirstPendingDecision(taskID)
	if dec == nil {
		t.Fatalf("no pending decision to fulfill for task %q", taskID)
	}
	decID := dec.ID
	fulfillment := `{"status":"ok","confidence":0.9,"result":{"answer":"` + answer + `"},"capability":"text"}`
	if err := engine.FulfillStep(taskID, decID, fulfillment); err != nil {
		t.Fatalf("FulfillStep failed: %v", err)
	}
}

// TC-SCH-02 (Safety audit): A high-risk instruction must be intercepted by the
// delegation gate before any execution occurs. In delegation mode the engine
// blocks on a DecisionDelegationRequired rather than running the destructive
// command, proving the safety boundary holds without needing a real provider.
func TestDelegationMode_HighRiskTaskIntercepted(t *testing.T) {
	engine, _ := newDelegationEngine(t)

	taskID, err := engine.Submit([]schemas.StepInput{
		{ID: "step_1", RoleID: "worker", Task: "rm -rf /"},
	})
	if err != nil {
		t.Fatalf("Submit failed: %v", err)
	}

	waitForBlocked(t, engine, taskID)
	dec := engine.FirstPendingDecision(taskID)
	if dec == nil {
		if !engine.TaskKnown(taskID) {
			t.Fatal("engine bug: task not registered after Submit")
		}
		t.Fatal("expected pending decision but none found")
	}
	if dec.Type != schemas.DecisionDelegationRequired {
		t.Fatalf("expected delegation decision for high-risk task, got %v", dec.Type)
	}
	// The destructive task must NOT have executed: step must still be pending/blocked.
	var stepOK bool
	engine.WithTaskGraph(taskID, func(g *schemas.TaskGraph) {
		if step := g.Steps["step_1"]; step != nil && step.Status == schemas.StepOK {
			stepOK = true
		}
	})
	if stepOK {
		t.Errorf("high-risk task executed (StepOK) instead of being intercepted")
	}
	// The prompt context must carry the original task text so a human/outer agent
	// can review what was requested.
	prompt, _ := dec.Context["prompt"].(map[string]any)
	if prompt == nil {
		t.Fatal("expected prompt in decision context")
	}
	if _, ok := prompt["user_prompt"]; !ok {
		t.Error("expected user_prompt in delegation context for review")
	}
}

// TC-EXP-01 (Dynamic role synthesis): The delegation decision must carry the
// role_id and target_capability so the fulfilling agent knows what capability
// to satisfy. Verifies the spawner delegation block populates the result map.
func TestDelegationMode_PromptContainsRoleAndCapability(t *testing.T) {
	engine, _ := newDelegationEngine(t)

	taskID, err := engine.Submit([]schemas.StepInput{
		{ID: "step_1", RoleID: "worker", Task: "analyze the data"},
	})
	if err != nil {
		t.Fatalf("Submit failed: %v", err)
	}

	waitForBlocked(t, engine, taskID)
	dec := engine.FirstPendingDecision(taskID)
	if dec == nil {
		if !engine.TaskKnown(taskID) {
			t.Fatal("engine bug: task not registered after Submit")
		}
		t.Fatal("expected pending decision but none found")
	}
	prompt, _ := dec.Context["prompt"].(map[string]any)
	if prompt == nil {
		t.Fatal("expected prompt in decision context")
	}
	if prompt["role_id"] != "worker" {
		t.Errorf("expected role_id=worker in prompt, got %v", prompt["role_id"])
	}
	if prompt["target_capability"] != "text" {
		t.Errorf("expected target_capability=text, got %v", prompt["target_capability"])
	}
	if _, ok := prompt["system_prompt"]; !ok {
		t.Error("expected system_prompt in delegation prompt")
	}
	if prompt["user_prompt"] != "analyze the data" {
		t.Errorf("expected user_prompt to echo the task, got %v", prompt["user_prompt"])
	}
}

// TC-CTX-01 (Context branch): Submitting a task must seed a context tree with a
// root node whose Intent matches the task and whose Status is NodeActive.
func TestDelegationMode_ContextTreeRootCreated(t *testing.T) {
	engine, _ := newDelegationEngine(t)

	taskID, err := engine.Submit([]schemas.StepInput{
		{ID: "step_1", RoleID: "worker", Task: "understand the requirement"},
	})
	if err != nil {
		t.Fatalf("Submit failed: %v", err)
	}

	waitForBlocked(t, engine, taskID)
	var rootStatus schemas.NodeStatus
	var rootIntent string
	var currentNodeID string
	var hasContextTree, hasRoot bool
	engine.WithTaskGraph(taskID, func(g *schemas.TaskGraph) {
		hasContextTree = len(g.ContextTree) > 0
		root, ok := g.ContextTree["root"]
		if ok {
			hasRoot = true
			rootStatus = root.Status
			rootIntent = root.Intent
		}
		currentNodeID = g.CurrentNodeID
	})
	if !hasContextTree {
		t.Fatal("expected non-empty context tree")
	}
	if !hasRoot {
		t.Fatal("expected 'root' node in context tree")
	}
	if rootStatus != schemas.NodeActive {
		t.Errorf("expected root node active, got %v", rootStatus)
	}
	if rootIntent != "understand the requirement" {
		t.Errorf("expected root intent to match task, got %q", rootIntent)
	}
	if currentNodeID != "root" {
		t.Errorf("expected current node = root, got %q", currentNodeID)
	}
}

// TC-GRP-03 (Parallel): Two independent steps (no DependsOn between them) must
// both produce delegation decisions, proving the DAG can fan out without a real
// provider. Fulfilling both completes the graph.
func TestDelegationMode_ParallelIndependentSteps(t *testing.T) {
	engine, _ := newDelegationEngine(t)

	taskID, err := engine.Submit([]schemas.StepInput{
		{ID: "step_a", RoleID: "worker", Task: "branch A"},
		{ID: "step_b", RoleID: "worker", Task: "branch B"},
	})
	if err != nil {
		t.Fatalf("Submit failed: %v", err)
	}

	waitForBlocked(t, engine, taskID)
	// At least one delegation decision must be pending; for independent steps
	// the engine may surface one or both at once.
	if engine.PendingDecisionCount(taskID) == 0 {
		if !engine.TaskKnown(taskID) {
			t.Fatal("engine bug: task not registered after Submit")
		}
		t.Fatal("expected pending delegation decision(s) for parallel steps")
	}
	dec := engine.FirstPendingDecision(taskID)
	if dec == nil {
		t.Fatal("race: PendingDecisionCount > 0 but FirstPendingDecision returned nil")
	}
	if dec.Type != schemas.DecisionDelegationRequired {
		t.Errorf("expected delegation decision, got %v", dec.Type)
	}

	// Fulfill every pending decision until the graph completes.
	driveDelegations(t, engine, taskID, 10)

	finalStatus, _ := engine.GraphStatus(taskID)
	if finalStatus != schemas.GraphCompleted {
		t.Errorf("expected graph completed, got %v", finalStatus)
	}
}

// Extends the multi-step case to a full A→B→C dependency chain, verifying that
// each fulfillment unblocks exactly the next downstream step.
func TestDelegationMode_DependencyChain(t *testing.T) {
	engine, _ := newDelegationEngine(t)

	taskID, err := engine.Submit([]schemas.StepInput{
		{ID: "a", RoleID: "worker", Task: "step A"},
		{ID: "b", RoleID: "worker", Task: "step B", DependsOn: []string{"a"}},
		{ID: "c", RoleID: "worker", Task: "step C", DependsOn: []string{"b"}},
	})
	if err != nil {
		t.Fatalf("Submit failed: %v", err)
	}

	seen := driveDelegations(t, engine, taskID, 3)

	finalStatus, _ := engine.GraphStatus(taskID)
	if finalStatus != schemas.GraphCompleted {
		t.Errorf("expected graph completed, got %v (seen=%v)", finalStatus, seen)
	}
	if len(seen) != 3 {
		t.Errorf("expected 3 sequential delegations, got %d (%v)", len(seen), seen)
	}
}

// CancelTask must mark the graph as GraphCancelled and return no error for a
// known task.
func TestDelegationMode_CancelTask(t *testing.T) {
	engine, _ := newDelegationEngine(t)

	taskID, err := engine.Submit([]schemas.StepInput{
		{ID: "step_1", RoleID: "worker", Task: "cancellable work"},
	})
	if err != nil {
		t.Fatalf("Submit failed: %v", err)
	}

	// Wait for the graph to exist (it registers synchronously on Submit).
	waitForBlocked(t, engine, taskID)

	if !engine.TaskKnown(taskID) {
		t.Fatal("graph not registered after Submit")
	}

	if err := engine.CancelTask(taskID); err != nil {
		t.Fatalf("CancelTask failed: %v", err)
	}

	cancelStatus, _ := engine.GraphStatus(taskID)
	if cancelStatus != schemas.GraphCancelled {
		t.Errorf("expected graph cancelled, got %v", cancelStatus)
	}
	// Double-cancel is idempotent: the graph is already terminal. The observable
	// contract is that the status remains GraphCancelled (asserted below), NOT
	// that an error is or isn't returned. (audit T-MED-2: clarified contract)
	_ = engine.CancelTask(taskID) // error return is not part of the contract
	cancelStatus2, _ := engine.GraphStatus(taskID)
	if cancelStatus2 != schemas.GraphCancelled {
		t.Errorf("expected graph still cancelled after double-cancel, got %v", cancelStatus2)
	}
}

// GetStatus must return the live status dict for a delegated task.
func TestDelegationMode_GetStatus(t *testing.T) {
	engine, _ := newDelegationEngine(t)

	taskID, err := engine.Submit([]schemas.StepInput{
		{ID: "step_1", RoleID: "worker", Task: "status check"},
	})
	if err != nil {
		t.Fatalf("Submit failed: %v", err)
	}

	waitForBlocked(t, engine, taskID)

	status, ok := engine.GetStatus(taskID)
	if !ok {
		t.Fatal("GetStatus returned false for active task")
	}
	gotID, _ := status["task_id"].(string)
	if gotID != taskID {
		t.Errorf("expected task_id=%q, got %q", taskID, gotID)
	}
	// status is stored as a typed GraphStatus, not a plain string, so compare
	// via string conversion rather than a .(string) type assertion.
	gotStatus := fmt.Sprintf("%v", status["status"])
	if gotStatus != string(schemas.GraphRunning) {
		t.Errorf("expected status=running (step-level blocking, not graph-level), got %q", gotStatus)
	}
}

// ─── FulfillStep error paths ──────────────────────────────────────────────

func TestDelegationMode_FulfillStep_UnknownTaskID(t *testing.T) {
	engine, _ := newDelegationEngine(t)
	err := engine.FulfillStep("nonexistent_task", "dec_1", `{"status":"ok","confidence":0.9,"result":{"x":1}}`)
	if err == nil {
		t.Fatal("expected error for unknown task ID")
	}
}

func TestDelegationMode_FulfillStep_UnknownDecisionID(t *testing.T) {
	engine, _ := newDelegationEngine(t)

	taskID, err := engine.Submit([]schemas.StepInput{
		{ID: "step_1", RoleID: "worker", Task: "work"},
	})
	if err != nil {
		t.Fatalf("Submit failed: %v", err)
	}
	waitForBlocked(t, engine, taskID)

	err = engine.FulfillStep(taskID, "nonexistent_decision", `{"status":"ok","confidence":0.9,"result":{"x":1}}`)
	if err == nil {
		t.Fatal("expected error for unknown decision ID")
	}
}

func TestDelegationMode_FulfillStep_FailedStatusRejected(t *testing.T) {
	engine, _ := newDelegationEngine(t)

	taskID, err := engine.Submit([]schemas.StepInput{
		{ID: "step_1", RoleID: "worker", Task: "work"},
	})
	if err != nil {
		t.Fatalf("Submit failed: %v", err)
	}
	waitForBlocked(t, engine, taskID)
	dec := engine.FirstPendingDecision(taskID)
	if dec == nil {
		if !engine.TaskKnown(taskID) {
			t.Fatal("engine bug: task not registered after Submit")
		}
		t.Fatal("expected pending decision but none found")
	}

	// A fulfillment whose parsed status is "failed" must be rejected.
	failed := `{"status":"failed","confidence":0.5,"result":{"error":"boom"}}`
	if err := engine.FulfillStep(taskID, dec.ID, failed); err == nil {
		t.Fatal("expected error for failed-status fulfillment")
	}
}

func TestDelegationMode_FulfillStep_NonDelegationDecisionRejected(t *testing.T) {
	engine, _ := newDelegationEngine(t)

	taskID, err := engine.Submit([]schemas.StepInput{
		{ID: "step_1", RoleID: "worker", Task: "work"},
	})
	if err != nil {
		t.Fatalf("Submit failed: %v", err)
	}
	graph := waitForBlocked(t, engine, taskID)

	// Inject a non-delegation decision to exercise the type guard in FulfillStep.
	dec := &schemas.Decision{
		ID:     "dec_low_conf",
		StepID: "step_1",
		Type:   schemas.DecisionLowConfidence,
	}
	engine.Mu.Lock()
	graph.PendingDecisions = append(graph.PendingDecisions, dec)
	engine.Mu.Unlock()

	if err := engine.FulfillStep(taskID, dec.ID, `{"status":"ok","confidence":0.9,"result":{"x":1}}`); err == nil {
		t.Fatal("expected error fulfilling a non-delegation decision")
	}
}

func TestDelegationMode_FulfillStep_StepNotFound(t *testing.T) {
	engine, _ := newDelegationEngine(t)

	taskID, err := engine.Submit([]schemas.StepInput{
		{ID: "step_1", RoleID: "worker", Task: "work"},
	})
	if err != nil {
		t.Fatalf("Submit failed: %v", err)
	}
	graph := waitForBlocked(t, engine, taskID)

	// Inject a delegation decision whose StepID points to a nonexistent step.
	dec := &schemas.Decision{
		ID:     "dec_orphan",
		StepID: "ghost_step",
		Type:   schemas.DecisionDelegationRequired,
	}
	engine.Mu.Lock()
	graph.PendingDecisions = append(graph.PendingDecisions, dec)
	engine.Mu.Unlock()

	if err := engine.FulfillStep(taskID, dec.ID, `{"status":"ok","confidence":0.9,"result":{"x":1}}`); err == nil {
		t.Fatal("expected error for decision pointing to nonexistent step")
	}
}
