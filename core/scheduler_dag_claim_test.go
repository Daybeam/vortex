package core

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/daybeam/vortex/schemas"
)

// controllableTaskStore wraps stubTaskStore with configurable Claim behavior.
// It allows tests to simulate Claim success, failure, error, and detect
// whether the engine lock is held during Claim execution.
type controllableTaskStore struct {
	stubTaskStore
	claimResult bool
	claimErr    error
	// claimHook is executed inside Claim before returning. Tests use it
	// to assert lock state (e.g., try acquiring s.Mu to verify it's not held).
	claimHook func()
}

func (s *controllableTaskStore) Claim(ctx context.Context, taskID, stepID string) (bool, error) {
	if s.claimHook != nil {
		s.claimHook()
	}
	return s.claimResult, s.claimErr
}

// ─── Regression: ClaimTask two-phase claim (audit 2026-12-02) ───
// These tests verify that:
// 1. taskStore.Claim() is called outside the engine lock (no I/O under lock)
// 2. Claim errors are not silently discarded
// 3. The step status is correctly set to Running only when Claim succeeds

// TestClaimTask_ClaimError_NotSilentlyDropped verifies that when taskStore.Claim
// returns an error, ClaimTask returns false instead of treating it as "already claimed".
// Regression for audit MEDIUM-1: the old code used `ok, _ := ...` which silently
// discarded errors, masking system faults (e.g., DB connection failure) as "step
// already claimed by another node", causing the step to never be scheduled.
func TestClaimTask_ClaimError_NotSilentlyDropped(t *testing.T) {
	s, _ := newAbortTestEngine(t)
	defer s.Stop()
	s.taskStore = &controllableTaskStore{
		claimResult: false,
		claimErr:    context.DeadlineExceeded,
	}

	graph := &schemas.TaskGraph{
		TaskID: "task-claim-err",
		Steps:  map[string]*schemas.Step{"s1": {ID: "s1", Status: schemas.StepPending}},
		Status: schemas.GraphRunning,
	}
	injectTestGraph(t, s, graph)

	if ok := s.ClaimTask("s1"); ok {
		t.Fatal("expected ClaimTask to return false when Claim returns error")
	}

	// Step should still be Pending (not marked as Running)
	s.Mu.RLock()
	status := s.graphs["task-claim-err"].Steps["s1"].Status
	s.Mu.RUnlock()
	if status != schemas.StepPending {
		t.Fatalf("expected step status Pending, got %v", status)
	}
}

// TestClaimTask_AlreadyClaimed_ReturnsFalse verifies that when taskStore.Claim
// returns (false, nil) — meaning another node has claimed the step — ClaimTask
// correctly returns false.
func TestClaimTask_AlreadyClaimed_ReturnsFalse(t *testing.T) {
	s, _ := newAbortTestEngine(t)
	defer s.Stop()
	s.taskStore = &controllableTaskStore{
		claimResult: false,
		claimErr:    nil,
	}

	graph := &schemas.TaskGraph{
		TaskID: "task-claim-busy",
		Steps:  map[string]*schemas.Step{"s1": {ID: "s1", Status: schemas.StepPending}},
		Status: schemas.GraphRunning,
	}
	injectTestGraph(t, s, graph)

	if ok := s.ClaimTask("s1"); ok {
		t.Fatal("expected ClaimTask to return false when step already claimed")
	}
}

// TestClaimTask_Success_MarksRunning verifies the happy path: Claim succeeds
// and step is marked Running.
func TestClaimTask_Success_MarksRunning(t *testing.T) {
	s, _ := newAbortTestEngine(t)
	defer s.Stop()
	s.taskStore = &controllableTaskStore{
		claimResult: true,
		claimErr:    nil,
	}

	graph := &schemas.TaskGraph{
		TaskID: "task-claim-ok",
		Steps:  map[string]*schemas.Step{"s1": {ID: "s1", Status: schemas.StepPending}},
		Status: schemas.GraphRunning,
	}
	injectTestGraph(t, s, graph)

	if ok := s.ClaimTask("s1"); !ok {
		t.Fatal("expected ClaimTask to return true on successful claim")
	}

	s.Mu.RLock()
	status := s.graphs["task-claim-ok"].Steps["s1"].Status
	s.Mu.RUnlock()
	if status != schemas.StepRunning {
		t.Fatalf("expected step status Running, got %v", status)
	}
}

// TestClaimTask_LockNotHeldDuringClaim verifies that the engine lock is NOT
// held while taskStore.Claim() executes. This is the core regression test for
// audit HIGH-1: the old code held s.Mu.Lock() during Claim, blocking all other
// engine operations during I/O.
//
// The test works by having the controllableTaskStore's claimHook try to acquire
// s.Mu.Lock(). If the lock is held (the old behavior), this will deadlock and
// the test will time out. If the lock is not held (the fix), the hook acquires
// and releases it immediately.
func TestClaimTask_LockNotHeldDuringClaim(t *testing.T) {
	s, _ := newAbortTestEngine(t)
	defer s.Stop()

	lockAcquired := make(chan struct{})
	s.taskStore = &controllableTaskStore{
		claimResult: true,
		claimErr:    nil,
		claimHook: func() {
			// Try to acquire the engine lock. If ClaimTask holds it,
			// this will block forever and the test will time out.
			s.Mu.Lock()
			close(lockAcquired)
			s.Mu.Unlock()
		},
	}

	graph := &schemas.TaskGraph{
		TaskID: "task-lock-check",
		Steps:  map[string]*schemas.Step{"s1": {ID: "s1", Status: schemas.StepPending}},
		Status: schemas.GraphRunning,
	}
	injectTestGraph(t, s, graph)

	done := make(chan struct{})
	go func() {
		s.ClaimTask("s1")
		close(done)
	}()

	select {
	case <-lockAcquired:
		// Good: the lock was not held during Claim
	case <-time.After(3 * time.Second):
		t.Fatal("timeout: engine lock was held during taskStore.Claim() — two-phase claim is broken")
	}
	<-done
}

// TestClaimTask_StepTransitionedDuringClaim verifies that if another path
// (e.g., executeStep) transitions the step from Pending to Running while
// ClaimTask is in Phase 2 (outside lock), ClaimTask correctly detects this
// in Phase 3 and returns false instead of overwriting the status.
func TestClaimTask_StepTransitionedDuringClaim(t *testing.T) {
	s, _ := newAbortTestEngine(t)
	defer s.Stop()

	s.taskStore = &controllableTaskStore{
		claimResult: true,
		claimErr:    nil,
		claimHook: func() {
			// Simulate executeStep transitioning the step to Running
			// while ClaimTask is in Phase 2 (outside lock).
			s.Mu.Lock()
			if step := s.graphs["task-race"].Steps["s1"]; step != nil {
				step.Status = schemas.StepRunning
			}
			s.Mu.Unlock()
		},
	}

	graph := &schemas.TaskGraph{
		TaskID: "task-race",
		Steps:  map[string]*schemas.Step{"s1": {ID: "s1", Status: schemas.StepPending}},
		Status: schemas.GraphRunning,
	}
	injectTestGraph(t, s, graph)

	if ok := s.ClaimTask("s1"); ok {
		t.Fatal("expected ClaimTask to return false when step was transitioned by another path during claim")
	}
}

// TestClaimTask_GraphEvictedDuringClaim verifies that if the graph is evicted
// while ClaimTask is in Phase 2, ClaimTask returns false in Phase 3 instead
// of panicking.
func TestClaimTask_GraphEvictedDuringClaim(t *testing.T) {
	s, _ := newAbortTestEngine(t)
	defer s.Stop()

	s.taskStore = &controllableTaskStore{
		claimResult: true,
		claimErr:    nil,
		claimHook: func() {
			// Simulate graph eviction while ClaimTask is in Phase 2.
			s.Mu.Lock()
			delete(s.graphs, "task-evicted")
			s.Mu.Unlock()
		},
	}

	graph := &schemas.TaskGraph{
		TaskID: "task-evicted",
		Steps:  map[string]*schemas.Step{"s1": {ID: "s1", Status: schemas.StepPending}},
		Status: schemas.GraphRunning,
	}
	injectTestGraph(t, s, graph)

	if ok := s.ClaimTask("s1"); ok {
		t.Fatal("expected ClaimTask to return false when graph was evicted during claim")
	}
}

// ─── Regression: ClaimStep two-phase claim (audit 2026-12-02) ───

// TestClaimStep_ClaimError_NotSilentlyDropped verifies that ClaimStep also
// properly handles Claim errors.
func TestClaimStep_ClaimError_NotSilentlyDropped(t *testing.T) {
	s, _ := newAbortTestEngine(t)
	defer s.Stop()
	s.taskStore = &controllableTaskStore{
		claimResult: false,
		claimErr:    context.DeadlineExceeded,
	}

	graph := &schemas.TaskGraph{
		TaskID: "task-step-err",
		Steps:  map[string]*schemas.Step{"s1": {ID: "s1", Status: schemas.StepPending}},
		Status: schemas.GraphRunning,
	}
	injectTestGraph(t, s, graph)

	if ok := s.ClaimStep("task-step-err", "s1"); ok {
		t.Fatal("expected ClaimStep to return false when Claim returns error")
	}

	s.Mu.RLock()
	status := s.graphs["task-step-err"].Steps["s1"].Status
	s.Mu.RUnlock()
	if status != schemas.StepPending {
		t.Fatalf("expected step status Pending, got %v", status)
	}
}

// TestClaimStep_LockNotHeldDuringClaim verifies the engine lock is not held
// during Claim execution in ClaimStep.
func TestClaimStep_LockNotHeldDuringClaim(t *testing.T) {
	s, _ := newAbortTestEngine(t)
	defer s.Stop()

	lockAcquired := make(chan struct{})
	s.taskStore = &controllableTaskStore{
		claimResult: true,
		claimErr:    nil,
		claimHook: func() {
			s.Mu.Lock()
			close(lockAcquired)
			s.Mu.Unlock()
		},
	}

	graph := &schemas.TaskGraph{
		TaskID: "task-step-lock",
		Steps:  map[string]*schemas.Step{"s1": {ID: "s1", Status: schemas.StepPending}},
		Status: schemas.GraphRunning,
	}
	injectTestGraph(t, s, graph)

	done := make(chan struct{})
	go func() {
		s.ClaimStep("task-step-lock", "s1")
		close(done)
	}()

	select {
	case <-lockAcquired:
		// Good: the lock was not held during Claim
	case <-time.After(3 * time.Second):
		t.Fatal("timeout: engine lock was held during taskStore.Claim() in ClaimStep")
	}
	<-done
}

// TestClaimStep_Success_MarksRunning verifies the happy path for ClaimStep.
func TestClaimStep_Success_MarksRunning(t *testing.T) {
	s, _ := newAbortTestEngine(t)
	defer s.Stop()
	s.taskStore = &controllableTaskStore{
		claimResult: true,
		claimErr:    nil,
	}

	graph := &schemas.TaskGraph{
		TaskID: "task-step-ok",
		Steps:  map[string]*schemas.Step{"s1": {ID: "s1", Status: schemas.StepPending}},
		Status: schemas.GraphRunning,
	}
	injectTestGraph(t, s, graph)

	if ok := s.ClaimStep("task-step-ok", "s1"); !ok {
		t.Fatal("expected ClaimStep to return true on successful claim")
	}

	s.Mu.RLock()
	status := s.graphs["task-step-ok"].Steps["s1"].Status
	s.Mu.RUnlock()
	if status != schemas.StepRunning {
		t.Fatalf("expected step status Running, got %v", status)
	}
}

// TestClaimTask_ConcurrentSafe verifies that concurrent ClaimTask calls on the
// same step don't cause data races. Run with -race flag.
func TestClaimTask_ConcurrentSafe(t *testing.T) {
	s, _ := newAbortTestEngine(t)
	defer s.Stop()

	var claimCount int64
	s.taskStore = &controllableTaskStore{
		claimResult: true,
		claimErr:    nil,
		claimHook: func() {
			atomic.AddInt64(&claimCount, 1)
		},
	}

	graph := &schemas.TaskGraph{
		TaskID: "task-concurrent",
		Steps:  map[string]*schemas.Step{"s1": {ID: "s1", Status: schemas.StepPending}},
		Status: schemas.GraphRunning,
	}
	injectTestGraph(t, s, graph)

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.ClaimTask("s1")
		}()
	}
	wg.Wait()

	// At least one Claim call should have occurred
	if atomic.LoadInt64(&claimCount) == 0 {
		t.Fatal("expected at least one Claim call")
	}
}
