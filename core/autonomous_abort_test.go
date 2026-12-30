package core

import (
	"os"
	"testing"

	"github.com/daybeam/vortex/config"
	"github.com/daybeam/vortex/schemas"
)

func newAbortTestEngine(t *testing.T) (*DirectedEngine, *config.Registry) {
	t.Helper()
	reg := &config.Registry{
		Roles:     make(map[string]*config.Role),
		Providers: make(map[string]*config.ProviderConfig),
		System:    config.SystemSettings{},
	}
	logDir := t.TempDir()
	outDir := t.TempDir()
	logger := mustNewLogger(t, logDir, &config.SystemSettings{})
	// Close logger before t.TempDir() cleanup to prevent TempDir RemoveAll
	// races: the logger spawns a background goroutine for async log
	// compression (logger.go:335) that writes to logDir. Without Close(),
	// t.TempDir() cleanup can fail with "directory not empty".
	t.Cleanup(func() { logger.Close() })
	s := NewDirectedEngine(reg, nil, nil, nil, logger, nil, outDir, outDir, nil)
	return s, reg
}

func TestRequestAutonomousAbort_CreatesDecision(t *testing.T) {
	s, _ := newAbortTestEngine(t)
	defer s.Stop()

	graph := &schemas.TaskGraph{
		TaskID: "task-abort-1",
		Steps:  make(map[string]*schemas.Step),
		Status: schemas.GraphRunning,
	}
	step := &schemas.Step{ID: "s1", Status: schemas.StepRunning}
	graph.Steps["s1"] = step

	injectTestGraph(t, s, graph)

	s.RequestAutonomousAbort("task-abort-1", "s1", FailureClassCostOverrun, "cache 0% for 5 consecutive rounds")

	g := s.GetTaskGraph("task-abort-1")

	if len(g.PendingDecisions) != 1 {
		t.Fatalf("expected 1 pending decision, got %d", len(g.PendingDecisions))
	}
	dec := g.PendingDecisions[0]
	if dec.Type != schemas.DecisionAutonomousAbortRequested {
		t.Fatalf("expected decision type %s, got %s", schemas.DecisionAutonomousAbortRequested, dec.Type)
	}
	if fc, _ := dec.Context["failure_class"].(string); fc != string(FailureClassCostOverrun) {
		t.Fatalf("expected failure_class %s, got %s", FailureClassCostOverrun, fc)
	}
	hasConfirm, hasContinue := false, false
	for _, opt := range dec.Options {
		if opt == "confirm_abort" {
			hasConfirm = true
		}
		if opt == "continue" {
			hasContinue = true
		}
	}
	if !hasConfirm || !hasContinue {
		t.Fatalf("expected options [confirm_abort, continue], got %v", dec.Options)
	}
}

func TestSubmitDecision_ConfirmAbort_CancelsTask(t *testing.T) {
	s, _ := newAbortTestEngine(t)
	defer s.Stop()

	graph := &schemas.TaskGraph{
		TaskID: "task-abort-2",
		Steps:  make(map[string]*schemas.Step),
		Status: schemas.GraphRunning,
	}
	step := &schemas.Step{ID: "s1", Status: schemas.StepRunning}
	graph.Steps["s1"] = step

	ctx, _ := injectRunningTestGraph(t, s, graph)

	s.RequestAutonomousAbort("task-abort-2", "s1", FailureClassCostOverrun, "budget trajectory exceeds limit")

	decID := graph.PendingDecisions[0].ID

	if err := s.SubmitDecision("task-abort-2", decID, "confirm_abort"); err != nil {
		t.Fatalf("SubmitDecision failed: %v", err)
	}

	if graph.Status != schemas.GraphFailed {
		t.Fatalf("expected graph status GraphFailed, got %s", graph.Status)
	}
	if !graph.BudgetPaused {
		t.Fatal("expected BudgetPaused=true after confirm_abort")
	}

	select {
	case <-ctx.Done():
	default:
		t.Fatal("cancel func should have been called")
	}
}

func TestSubmitDecision_Continue_ResumesTask(t *testing.T) {
	s, _ := newAbortTestEngine(t)
	defer s.Stop()

	graph := &schemas.TaskGraph{
		TaskID: "task-abort-3",
		Steps:  make(map[string]*schemas.Step),
		Status: schemas.GraphRunning,
	}
	step := &schemas.Step{ID: "s1", Status: schemas.StepRunning}
	graph.Steps["s1"] = step

	injectTestGraph(t, s, graph)

	s.RequestAutonomousAbort("task-abort-3", "s1", FailureClassCostOverrun, "false alarm")
	decID := graph.PendingDecisions[0].ID

	if err := s.SubmitDecision("task-abort-3", decID, "continue"); err != nil {
		t.Fatalf("SubmitDecision failed: %v", err)
	}

	if step.Status != schemas.StepPending {
		t.Fatalf("expected step status StepPending after continue, got %s", step.Status)
	}
}

func TestRequestAutonomousAbort_NilGraph_NoPanic(t *testing.T) {
	s, _ := newAbortTestEngine(t)
	defer s.Stop()

	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("should not panic on nil graph: %v", r)
		}
	}()
	s.RequestAutonomousAbort("nonexistent", "s1", FailureClassCostOverrun, "test")
}

func TestMain(m *testing.M) {
	// ACP mock server re-exec pattern: when the env var is set, the test
	// binary re-execs itself as a mock ACP server instead of running tests.
	// See core/acp_client_test.go.
	if os.Getenv("ACP_MOCK_SERVER") != "" {
		acpMockServerMain()
		os.Exit(0)
	}

	// The core suite exercises the provider path end to end, so it must not
	// inherit a deployment mode that never calls a provider.
	//
	// VORTEX_DELEGATION_MODE=true (config/loader_defaults.go:140) makes the
	// Spawner return the compiled prompt instead of calling a model. Running
	// the suite inside such a harness turned six tests that assert on real
	// provider behaviour into timeouts that read like engine bugs:
	// TestScheduler_ProactiveRateLimiting ("expected at least 2 provider
	// calls, got 0"), the three TestSubmit_* terminal-event tests, and
	// TestSubmit_TaskContextDerivedFromLifecycleCtx. Same cause made two
	// audit-gate cases fail (2026-12-24).
	//
	// This removes no coverage: delegation mode has its own tests, and they set
	// Registry.System.DelegationMode directly (delegation_mode_test.go,
	// planner_delegation_skip_test.go, prompt_assembler_memorybank_test.go,
	// audit_gate_test.go) rather than depending on ambient configuration.
	os.Unsetenv("VORTEX_DELEGATION_MODE")

	os.Exit(m.Run())
}
