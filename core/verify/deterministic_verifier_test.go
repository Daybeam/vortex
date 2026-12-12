package verify

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/daybeam/vortex/schemas"
)

func TestFileExistsVerifier_FilePresent(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "output.txt")
	os.WriteFile(f, []byte("hello"), 0644)

	v := &FileExistsVerifier{}
	passed, msg, err := v.Verify(context.Background(), dir, map[string]any{"path": "output.txt"})
	if err != nil || !passed {
		t.Errorf("expected pass, got passed=%v msg=%q err=%v", passed, msg, err)
	}
}

func TestFileExistsVerifier_FileMissing(t *testing.T) {
	v := &FileExistsVerifier{}
	passed, msg, err := v.Verify(context.Background(), t.TempDir(), map[string]any{"path": "nonexistent.txt"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if passed {
		t.Error("expected fail for missing file")
	}
	if msg == "" {
		t.Error("expected non-empty failure message")
	}
}

func TestFileExistsVerifier_FileEmpty(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "empty.txt")
	os.WriteFile(f, []byte{}, 0644)

	v := &FileExistsVerifier{}
	passed, _, _ := v.Verify(context.Background(), dir, map[string]any{"path": "empty.txt"})
	if passed {
		t.Error("expected fail for empty file")
	}
}

func TestFileExistsVerifier_MissingPathParam(t *testing.T) {
	v := &FileExistsVerifier{}
	passed, msg, _ := v.Verify(context.Background(), "", map[string]any{})
	if passed {
		t.Error("expected fail for missing path param")
	}
	if msg == "" {
		t.Error("expected non-empty failure message")
	}
}

func TestCommandPassVerifier_Success(t *testing.T) {
	v := &CommandPassVerifier{}
	var cmd string
	if runtime.GOOS == "windows" {
		cmd = "echo hello"
	} else {
		cmd = "true"
	}
	passed, msg, err := v.Verify(context.Background(), t.TempDir(), map[string]any{"command": cmd})
	if err != nil || !passed {
		t.Errorf("expected pass, got passed=%v msg=%q err=%v", passed, msg, err)
	}
}

func TestCommandPassVerifier_Failure(t *testing.T) {
	v := &CommandPassVerifier{}
	var cmd string
	if runtime.GOOS == "windows" {
		cmd = "exit 1"
	} else {
		cmd = "false"
	}
	passed, msg, _ := v.Verify(context.Background(), t.TempDir(), map[string]any{"command": cmd})
	if passed {
		t.Error("expected fail for failing command")
	}
	if msg == "" {
		t.Error("expected non-empty failure message")
	}
}

func TestRunDeterministicChecks_AllPass(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "result.json")
	os.WriteFile(f, []byte(`{"status":"ok"}`), 0644)

	checks := []schemas.DeterministicCheck{
		{Type: "file_exists", Params: map[string]any{"path": "result.json"}},
	}
	passed, msg, failType := RunDeterministicChecks(context.Background(), dir, checks, nil)
	if !passed {
		t.Errorf("expected all checks to pass, got msg=%q failType=%q", msg, failType)
	}
}

func TestRunDeterministicChecks_FirstFailsShortCircuits(t *testing.T) {
	dir := t.TempDir()
	checks := []schemas.DeterministicCheck{
		{Type: "file_exists", Params: map[string]any{"path": "missing.txt"}},
		{Type: "file_exists", Params: map[string]any{"path": "also_missing.txt"}},
	}
	passed, msg, failType := RunDeterministicChecks(context.Background(), dir, checks, nil)
	if passed {
		t.Error("expected fail")
	}
	if failType != "schema_violation" {
		t.Errorf("expected schema_violation, got %q", failType)
	}
	if msg == "" {
		t.Error("expected non-empty failure message")
	}
}

func TestRunDeterministicChecks_UnknownTypeSkipped(t *testing.T) {
	checks := []schemas.DeterministicCheck{
		{Type: "unknown_verifier", Params: map[string]any{}},
	}
	passed, _, _ := RunDeterministicChecks(context.Background(), t.TempDir(), checks, nil)
	if !passed {
		t.Error("unknown verifier types should be skipped, not fail")
	}
}

func TestRunDeterministicChecks_EmptyListPasses(t *testing.T) {
	passed, _, _ := RunDeterministicChecks(context.Background(), t.TempDir(), nil, nil)
	if !passed {
		t.Error("empty check list should pass")
	}
}

func TestCommandPassVerifier_EnvInjection(t *testing.T) {
	v := &CommandPassVerifier{}
	dir := t.TempDir()

	var cmd string
	if runtime.GOOS == "windows" {
		cmd = "echo hello"
	} else {
		cmd = "true"
	}

	taskCtx := &TaskCheckContext{
		Charter: &schemas.TaskCharter{
			Goals:    []string{"api.target.com", "*.target.com"},
			NonGoals: []string{"example.com.evil.com"},
		},
	}
	ctx := WithTaskCheckContext(context.Background(), taskCtx)
	passed, msg, err := v.Verify(ctx, dir, map[string]any{
		"command": cmd,
		"env":     map[string]any{"TARGET_HOST": "{{target_host}}"},
	})
	if err != nil || !passed {
		t.Errorf("expected pass with env injection, got passed=%v msg=%q err=%v", passed, msg, err)
	}
}

func TestCommandPassVerifier_EnvTemplateSubstitution(t *testing.T) {
	taskCtx := &TaskCheckContext{
		Charter: &schemas.TaskCharter{
			Goals:    []string{"api.target.com", "*.target.com"},
			NonGoals: []string{"example.com.evil.com"},
		},
	}
	got := resolveTemplate("{{charter_goals}}", taskCtx)
	want := "api.target.com\n*.target.com"
	if got != want {
		t.Errorf("charter_goals: got %q, want %q", got, want)
	}

	got = resolveTemplate("{{charter_non_goals}}", taskCtx)
	want = "example.com.evil.com"
	if got != want {
		t.Errorf("charter_non_goals: got %q, want %q", got, want)
	}

	got = resolveTemplate("{{target_host}}", taskCtx)
	want = "api.target.com"
	if got != want {
		t.Errorf("target_host: got %q, want %q", got, want)
	}
}

func TestCommandPassVerifier_EnvNilTaskCtx(t *testing.T) {
	got := resolveTemplate("{{charter_goals}}", nil)
	if got != "" {
		t.Errorf("nil taskCtx should resolve to empty, got %q", got)
	}

	got = resolveTemplate("{{target_host}}", &TaskCheckContext{})
	if got != "" {
		t.Errorf("nil Charter should resolve to empty, got %q", got)
	}
}

func TestCommandPassVerifier_EnvSanitization(t *testing.T) {
	err := sanitizeEnvValue("clean value")
	if err != nil {
		t.Errorf("clean value should pass: %v", err)
	}

	err = sanitizeEnvValue("value with\nnewline")
	if err == nil {
		t.Error("newline in env value should be rejected")
	}

	err = sanitizeEnvValue("value with\rreturn")
	if err == nil {
		t.Error("carriage return in env value should be rejected")
	}

	err = sanitizeEnvValue("value with\x00null")
	if err == nil {
		t.Error("null byte in env value should be rejected")
	}
}
