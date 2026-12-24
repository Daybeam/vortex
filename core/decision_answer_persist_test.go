package core

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/daybeam/vortex/config"
	"github.com/daybeam/vortex/core/obs"
	"github.com/daybeam/vortex/core/sieve"
	"github.com/daybeam/vortex/schemas"
	"github.com/daybeam/vortex/store"
)

// Regression tests for O25 (docs/audit/unwired-code-register.md §O25).
//
// The choice switch in SubmitDecisionWithPayload applies skip|abort|retry|... to
// the in-memory graph and never called persistGraph — the only writer of
// outputs/<task>/manifest.json and of the durable task-state row. An answer was
// therefore durable only if some other path in the same process happened to
// persist afterwards. CancelTask did persist, which is why cancelling a task
// settled its row while aborting it left the row saying `running` even though
// submit_decision had returned {"ok":true} (measured: task_f31f1868, 14 such
// rows in orchestrator_runtime.db). Inside a live engine the run loop's next
// checkpoint hides the defect; what it bites is the short-lived process pattern
// — rehydrate a task, answer the decision, exit.
//
// These tests pin the answer itself to disk and to the registry, so a future
// refactor that moves the switch cannot silently make answers transient again.

// recordingTaskRegistry captures every state write so a test can assert what a
// later process would read back. The embedded nil interface makes any un-implemented
// method call panic loudly rather than silently return zero values.
type recordingTaskRegistry struct {
	store.TaskRegistry
	mu     sync.Mutex
	states []string
}

func (r *recordingTaskRegistry) SaveTask(_ context.Context, _, status string, _ []byte) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.states = append(r.states, status)
	return nil
}

func (r *recordingTaskRegistry) last() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.states) == 0 {
		return "<no write>"
	}
	return r.states[len(r.states)-1]
}

func newAnswerTestEngine(t *testing.T) (*DirectedEngine, string) {
	t.Helper()
	lifecycleCtx, lifecycleCancel := context.WithCancel(context.Background())

	outputBase := t.TempDir()
	reg := &recordingTaskRegistry{}
	s := &DirectedEngine{
		logger:          mustNewLogger(t, t.TempDir(), nil),
		outputBase:      outputBase,
		graphs:          make(map[string]*schemas.TaskGraph),
		doneChans:       make(map[string]chan struct{}),
		bgWg:            sync.WaitGroup{},
		sieve:           sieve.NewSieve(1),
		spawner:         &Spawner{},
		notifyChan:      make(chan struct{}),
		lifecycleCtx:    lifecycleCtx,
		lifecycleCancel: lifecycleCancel,
		TaskRegistry:    reg,
		registry:        &config.Registry{System: config.SystemSettings{}},
	}

	// Stop the engine BEFORE its output directory is removed.
	//
	// completeTerminalFinalization hands three jobs to goBackground (reflect,
	// deliverArtifacts, dispatchNotifications), and deliverArtifacts re-persists
	// the graph — so manifest.json is written again *after* the command that
	// triggered it has returned. Removing the temp dir while that goroutine is
	// still running fails with "directory not empty" intermittently, and the
	// failure looks like a leak in the engine rather than an owner that stopped
	// reading too early (Docker -race, 2026-12-24: 5/60 runs).
	//
	// Registered AFTER t.TempDir() so it runs BEFORE the temp dirs are removed
	// (cleanups are LIFO). bgWg is exactly the set of goroutines that may still
	// touch outputBase.
	t.Cleanup(func() {
		lifecycleCancel()
		s.bgWg.Wait()
	})

	return s, outputBase
}

// newBlockedGraph is the state the engine leaves behind when a step fails and a
// decision is parked: graph running, one blocked step, one pending decision.
func newBlockedGraph(taskID string) *schemas.TaskGraph {
	return &schemas.TaskGraph{
		TaskID: taskID,
		Status: schemas.GraphRunning,
		Steps: map[string]*schemas.Step{
			"s1": {ID: "s1", RoleID: "appworld_agent", Task: "do the thing", Status: schemas.StepBlocked},
		},
		PendingDecisions: []*schemas.Decision{{
			ID:      "dec_o25",
			StepID:  "s1",
			Type:    schemas.DecisionStepFailed,
			Options: []string{"skip", "abort"},
		}},
	}
}

// readManifest unmarshals the durable manifest the way a rehydrating process would.
func readManifest(t *testing.T, outputBase, taskID string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(outputBase, taskID, "manifest.json"))
	if err != nil {
		t.Fatalf("manifest.json not readable (that is O25 itself): %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("manifest.json unparsable: %v", err)
	}
	return m
}

func TestSubmitDecision_AbortIsDurable(t *testing.T) {
	s, outputBase := newAnswerTestEngine(t)
	taskID := "o25_abort_durable"
	graph := newBlockedGraph(taskID)
	injectTestGraph(t, s, graph)
	s.doneChans[taskID] = make(chan struct{})

	// The checkpoint that produced the stale `running` state in the field.
	s.persistGraph(graph)
	// No sleep needed: abort sets GraphFailed (terminal), and persistGraph
	// never debounces terminal writes (scheduler_persist.go H-5).

	if err := s.SubmitDecisionWithPayload(taskID, "dec_o25", "abort", ""); err != nil {
		t.Fatalf("SubmitDecisionWithPayload(abort): %v", err)
	}

	m := readManifest(t, outputBase, taskID)
	if m["status"] != string(schemas.GraphFailed) {
		t.Fatalf("manifest status = %v, want %q — the answer was applied in memory "+
			"and lost when the process exited (O25)", m["status"], schemas.GraphFailed)
	}
	if got := s.TaskRegistry.(*recordingTaskRegistry).last(); got != string(schemas.GraphFailed) {
		t.Fatalf("task-state row last written as %q, want %q", got, schemas.GraphFailed)
	}
}

func TestSubmitDecision_AnswerRemovesThePendingDecisionDurably(t *testing.T) {
	s, outputBase := newAnswerTestEngine(t)
	taskID := "o25_skip_checkpointed"
	graph := newBlockedGraph(taskID)
	injectTestGraph(t, s, graph)
	s.doneChans[taskID] = make(chan struct{})

	s.persistGraph(graph)
	time.Sleep(210 * time.Millisecond)

	if err := s.SubmitDecisionWithPayload(taskID, "dec_o25", "skip", ""); err != nil {
		t.Fatalf("SubmitDecisionWithPayload(skip): %v", err)
	}

	// A non-terminal answer still has to be checkpointed: a process that re-reads
	// this task must not re-offer a decision that has already been answered.
	m := readManifest(t, outputBase, taskID)
	pending, ok := m["pending_decisions"].([]any)
	if !ok {
		t.Fatalf("manifest has no pending_decisions array: %#v", m["pending_decisions"])
	}
	if len(pending) != 0 {
		t.Fatalf("durable pending_decisions = %v, want empty — the answer was not checkpointed (O25)", pending)
	}
	steps, _ := m["steps"].(map[string]any)
	s1, _ := steps["s1"].(map[string]any)
	if s1["status"] != string(schemas.StepSkipped) {
		t.Fatalf("durable step status = %v, want %q", s1["status"], schemas.StepSkipped)
	}
}

// Regression for the F9/E8 explicit-abort defect (2026-11-29): abort changed
// GraphFailed but skipped terminal finalization, so waiters and event consumers
// never observed task_failed and the final manifest/cleanup/notification path
// did not run. Both the multi-step and smart-routed decision entry points must
// finish exactly once without inventing terminal statuses for dependent steps.
func TestSubmitDecision_AbortFinalizesTerminalStateOnce(t *testing.T) {
	for _, smartRouted := range []bool{false, true} {
		name := "multi_step"
		if smartRouted {
			name = "smart_routed"
		}
		t.Run(name, func(t *testing.T) {
			s, outputBase := newAnswerTestEngine(t)
			taskID := "abort_terminal_" + name
			graph := newBlockedGraph(taskID)
			graph.IsSmartRouted = smartRouted
			graph.FailureClass = "transient"
			graph.RootCause = "transient"
			graph.Steps["s2"] = &schemas.Step{ID: "s2", Status: schemas.StepPending, DependsOn: []string{"s1"}}
			injectTestGraph(t, s, graph)
			done := make(chan struct{})
			s.doneChans[taskID] = done

			ctx, cancel := context.WithCancel(s.lifecycleCtx)
			t.Cleanup(cancel)
			finished := make(chan struct{})
			runDone := finished
			go func() {
				s.run(ctx, taskID)
				close(finished)
			}()
			time.Sleep(20 * time.Millisecond)
			// addDecision closes doneChans to wake WaitTask callers. That notification
			// is not terminal finalization; abort must still run the terminal path.
			s.broadcastDone(taskID)

			var mu sync.Mutex
			var failures []obs.AgentEvent
			unsub := obs.DefaultBus.SubscribeWithCancel(string(obs.EventTaskFailed), func(ev obs.AgentEvent) error {
				if ev.TaskID != taskID || ev.StepID != "" {
					return nil
				}
				mu.Lock()
				failures = append(failures, ev)
				mu.Unlock()
				return nil
			})
			t.Cleanup(unsub)

			if err := s.SubmitDecision(taskID, "dec_o25", "abort"); err != nil {
				t.Fatalf("SubmitDecision(abort): %v", err)
			}
			if runDone != nil {
				select {
				case <-runDone:
				case <-time.After(time.Second):
					t.Fatal("run loop did not stop after abort was finalized")
				}
			}
			if graph.Status != schemas.GraphFailed {
				t.Fatalf("graph status = %s, want failed", graph.Status)
			}
			if graph.CompletedAt == nil {
				t.Error("abort left CompletedAt unset: terminal finalization did not run")
			}
			if got := graph.Steps["s2"].Status; got != schemas.StepPending {
				t.Errorf("dependent step status = %s, want pending", got)
			}
			if len(graph.PendingDecisions) != 0 {
				t.Errorf("finalized abort acquired new pending decisions: %v", graph.PendingDecisions)
			}
			select {
			case <-done:
			default:
				t.Error("abort left the existing done channel open")
			}

			if err := s.SubmitDecision(taskID, "dec_o25", "abort"); err == nil {
				t.Error("duplicate abort unexpectedly succeeded")
			}
			s.finalize(graph)
			s.bgWg.Wait()

			mu.Lock()
			gotEvents := len(failures)
			var payload map[string]any
			if gotEvents == 1 {
				payload = failures[0].Payload
			}
			mu.Unlock()
			if gotEvents != 1 {
				t.Fatalf("graph-level task_failed events = %d, want exactly 1", gotEvents)
			}
			if payload["failure_class"] != "transient" || payload["root_cause"] != "transient" {
				t.Errorf("terminal failure payload = %#v, want retained classification", payload)
			}
			if got := len(s.GetNotifications()); got != 1 {
				t.Errorf("terminal notification records = %d, want 1", got)
			}

			manifest := readManifest(t, outputBase, taskID)
			if manifest["status"] != string(schemas.GraphFailed) {
				t.Errorf("manifest status = %v, want failed", manifest["status"])
			}
			if manifest["completed_at"] == nil {
				t.Error("final manifest has no completed_at")
			}
			steps, _ := manifest["steps"].(map[string]any)
			s2, _ := steps["s2"].(map[string]any)
			if s2["status"] != string(schemas.StepPending) {
				t.Errorf("manifest dependent step status = %v, want pending", s2["status"])
			}
		})
	}
}
