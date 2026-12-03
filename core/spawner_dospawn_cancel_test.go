package core

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/daybeam/vortex/config"
	"github.com/daybeam/vortex/store"
)

// TestDoSpawn_ContextCancelled_PersistsTrace (E1 regression):
// Verifies that when the context is cancelled during doSpawn, the partial
// trace is persisted to the task store via persistTraceOnError. Without E1,
// the context-cancelled path returned early without persisting, losing any
// tool interactions from prior turns.
//
// Source: docs/plan/WEAK_NETWORK_RESUME_PLAN.md §E1
func TestDoSpawn_ContextCancelled_PersistsTrace(t *testing.T) {
	// Mock server that returns a valid SSE streaming response.
	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		fmt.Fprintf(w, "data: {\"choices\": [{\"delta\": {\"content\": \"done\"}}]}\n\n")
		fmt.Fprintf(w, "data: {\"choices\": [{\"delta\": {}, \"finish_reason\": \"stop\"}]}\n\n")
		fmt.Fprintln(w, "data: [DONE]")
		w.(http.Flusher).Flush()
	}))
	defer okSrv.Close()

	reg := &config.Registry{
		DefaultProvider: "global_main",
		Providers: map[string]*config.ProviderConfig{
			"global_main": {
				Provider: "openai",
				Model:    "gpt-4o",
				BaseURL:  okSrv.URL,
				APIKey:   "fake-ok",
			},
		},
		Roles: map[string]*config.Role{
			"test_role": {
				ID: "test_role",
			},
		},
		System: config.SystemSettings{
			ConfidenceThreshold: 0.7,
		},
	}

	mockStore := &recordingTaskStore{}
	logDir := t.TempDir()
	logger := mustNewLogger(t, logDir, &config.SystemSettings{})
	s := NewSpawner(reg, mockStore, nil, logger, nil, "outputs")

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // pre-cancel so doSpawn hits the ctx.Err() check on the first turn

	hub := NewContextHub(reg, nil, nil)
	req := &SpawnRequest{
		TaskID: "task-cancel-e1",
		StepID: "step-1",
		RoleID: "test_role",
		Task:   "test context cancelled trace persistence",
		Hub:    hub,
	}

	_, _ = s.doSpawn(ctx, req)

	if mockStore.setCallCount == 0 {
		t.Fatal("expected persistTraceOnError to write to task store on context cancellation, but Set was never called")
	}
	if mockStore.lastSetTaskID != "task-cancel-e1" {
		t.Errorf("expected taskID 'task-cancel-e1', got %q", mockStore.lastSetTaskID)
	}
	if mockStore.lastSetStepID != "step-1" {
		t.Errorf("expected stepID 'step-1', got %q", mockStore.lastSetStepID)
	}
	if mockStore.lastSetResult == nil {
		t.Fatal("expected non-nil StepResult from persistTraceOnError")
	}
}

// TestDoSpawn_ContextCancelled_NilTaskStoreNoPanic (E1 nil-safety):
// Ensures persistTraceOnError on the context-cancelled path is nil-safe
// when taskStore is nil (same guarantee as the max-turns path).
func TestDoSpawn_ContextCancelled_NilTaskStoreNoPanic(t *testing.T) {
	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		fmt.Fprintf(w, "data: {\"choices\": [{\"delta\": {\"content\": \"done\"}}]}\n\n")
		fmt.Fprintf(w, "data: {\"choices\": [{\"delta\": {}, \"finish_reason\": \"stop\"}]}\n\n")
		fmt.Fprintln(w, "data: [DONE]")
		w.(http.Flusher).Flush()
	}))
	defer okSrv.Close()

	reg := &config.Registry{
		DefaultProvider: "global_main",
		Providers: map[string]*config.ProviderConfig{
			"global_main": {
				Provider: "openai",
				Model:    "gpt-4o",
				BaseURL:  okSrv.URL,
				APIKey:   "fake-ok",
			},
		},
		Roles: map[string]*config.Role{
			"test_role": {
				ID: "test_role",
			},
		},
		System: config.SystemSettings{
			ConfidenceThreshold: 0.7,
		},
	}

	logDir := t.TempDir()
	logger := mustNewLogger(t, logDir, &config.SystemSettings{})
	// Spawner with nil taskStore — persistTraceOnError must be a no-op.
	s := NewSpawner(reg, nil, nil, logger, nil, "outputs")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	hub := NewContextHub(reg, nil, nil)
	req := &SpawnRequest{
		TaskID: "task-cancel-nil",
		StepID: "step-1",
		RoleID: "test_role",
		Task:   "test nil taskStore no panic",
		Hub:    hub,
	}

	// Should not panic.
	_, _ = s.doSpawn(ctx, req)
}

// Ensure recordingTaskStore satisfies store.ITaskStore (compile-time check).
var _ store.ITaskStore = (*recordingTaskStore)(nil)
