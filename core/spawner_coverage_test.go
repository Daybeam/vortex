package core

import (
	"context"
	"strings"
	"testing"

	"github.com/daybeam/vortex/config"
	"github.com/daybeam/vortex/schemas"
	"github.com/daybeam/vortex/store"
)

// ─── Spawner test coverage (audit 2026-12-02 HIGH-3) ───
// These tests cover paths missing from spawner_test.go:
// - Role not found error path
// - Nil Hub auto-creation in prepareSpawn
// - stagnationStep grace-window logic
// - failedOutput / partialEchoOutput format

// TestSpawner_PrepareSpawn_RoleNotFound verifies that prepareSpawn returns
// a clear error when the RoleID does not exist in the registry.
func TestSpawner_PrepareSpawn_RoleNotFound(t *testing.T) {
	reg := &config.Registry{
		Roles:  map[string]*config.Role{},
		Skills: map[string]*config.Skill{},
		MCPs:   map[string]*config.MCPDef{},
	}
	logDir := t.TempDir()
	logger := mustNewLogger(t, logDir, &config.SystemSettings{})
	t.Cleanup(func() { logger.Close() })

	s := &Spawner{registry: reg, logger: logger}
	hub := NewContextHub(reg, nil, nil)

	req := &SpawnRequest{RoleID: "nonexistent", TaskID: "t1", StepID: "s1", Hub: hub}
	_, _, err := s.prepareSpawn(context.Background(), req)
	if err == nil {
		t.Fatal("expected error for nonexistent role")
	}
	if !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected 'not found' in error, got: %v", err)
	}
}

// TestSpawner_PrepareSpawn_NilHub_AutoCreated verifies that prepareSpawn
// auto-creates a Hub when req.Hub is nil, instead of panicking.
func TestSpawner_PrepareSpawn_NilHub_AutoCreated(t *testing.T) {
	reg := &config.Registry{
		Roles: map[string]*config.Role{
			"worker": {ID: "worker", BaseCapability: "text"},
		},
		Skills: map[string]*config.Skill{},
		MCPs:   map[string]*config.MCPDef{},
	}
	logDir := t.TempDir()
	logger := mustNewLogger(t, logDir, &config.SystemSettings{})
	t.Cleanup(func() { logger.Close() })

	s := &Spawner{registry: reg, logger: logger}

	req := &SpawnRequest{RoleID: "worker", TaskID: "t1", StepID: "s1", Hub: nil}
	// prepareSpawn should auto-create Hub and not panic.
	// It may return an error (e.g. capability validation), but the nil Hub
	// auto-creation path must be safe.
	_, _, _ = s.prepareSpawn(context.Background(), req)

	// Verify Hub was auto-created.
	if req.Hub == nil {
		t.Fatal("expected Hub to be auto-created, but it is still nil")
	}
}

// TestStagnationStep_GraceWindow verifies the pure stagnation decision logic:
// - No action when repeats are at or below threshold
// - Hint on first exceed
// - Grace window defers kill
// - Kill after grace window expires
func TestStagnationStep_GraceWindow(t *testing.T) {
	const threshold = 3

	// At or below threshold → none
	for r := 1; r <= threshold; r++ {
		got := stagnationStep(r, 0, 0, threshold, false)
		if got != stagNone {
			t.Fatalf("repeats=%d: expected stagNone, got %s", r, got)
		}
	}

	// First exceed → hint (grace=0)
	got := stagnationStep(threshold+1, 0, 0, threshold, false)
	if got != stagHint {
		t.Fatalf("first exceed: expected stagHint, got %s", got)
	}

	// After hint, grace=0 → kill on next repeat
	got = stagnationStep(threshold+2, threshold+1, 0, threshold, true)
	if got != stagKill {
		t.Fatalf("after hint grace=0: expected stagKill, got %s", got)
	}

	// After hint, grace=2 → grace for 2 turns, then kill
	got = stagnationStep(threshold+2, threshold+1, 2, threshold, true)
	if got != stagGrace {
		t.Fatalf("grace=2 turn 1: expected stagGrace, got %s", got)
	}
	got = stagnationStep(threshold+3, threshold+1, 2, threshold, true)
	if got != stagGrace {
		t.Fatalf("grace=2 turn 2: expected stagGrace, got %s", got)
	}
	got = stagnationStep(threshold+4, threshold+1, 2, threshold, true)
	if got != stagKill {
		t.Fatalf("grace=2 turn 3: expected stagKill, got %s", got)
	}
}

// TestSpawner_FailedOutput_Format verifies that failedOutput produces a
// SpawnResult with the expected status and error message in Result and Warnings.
func TestSpawner_FailedOutput_Format(t *testing.T) {
	s := &Spawner{}
	result := s.failedOutput("text", "test error message")

	if result == nil {
		t.Fatal("expected non-nil result")
	}
	if result.Output.Status != schemas.StatusFailed {
		t.Fatalf("expected status %s, got %s", schemas.StatusFailed, result.Output.Status)
	}
	errMsg, _ := result.Output.Result["error"].(string)
	if !strings.Contains(errMsg, "test error message") {
		t.Fatalf("expected Result['error'] to contain 'test error message', got: %s", errMsg)
	}
	if len(result.Output.Warnings) == 0 || !strings.Contains(result.Output.Warnings[0], "test error message") {
		t.Fatalf("expected Warnings to contain 'test error message'")
	}
}

// TestSpawner_PartialEchoOutput_Format verifies that partialEchoOutput
// produces a SpawnResult with partial status and echo-related error.
func TestSpawner_PartialEchoOutput_Format(t *testing.T) {
	s := &Spawner{}
	trace := []store.ToolInteraction{
		{ToolName: "read_file"},
		{ToolName: "write_file"},
	}
	result := s.partialEchoOutput("text", "echo detected", trace)

	if result == nil {
		t.Fatal("expected non-nil result")
	}
	if result.Output.Status != schemas.StatusPartial {
		t.Fatalf("expected status %s, got %s", schemas.StatusPartial, result.Output.Status)
	}
	errMsg, _ := result.Output.Result["error"].(string)
	if !strings.Contains(errMsg, "echo detected") {
		t.Fatalf("expected Result['error'] to contain 'echo detected', got: %s", errMsg)
	}
	toolsUsed, _ := result.Output.Result["tools_used"].([]string)
	if len(toolsUsed) != 2 {
		t.Fatalf("expected 2 tools used, got %d", len(toolsUsed))
	}
}
