package core

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/daybeam/vortex/core/cost"
	"github.com/daybeam/vortex/schemas"
)

// Regression for ENGINE_EVAL_VALIDATION_PLAN-2026-11-27.md §F8: the old test
// called CostTracker.Record manually, so it did not prove the production spawn
// path writes provider usage into the ledger. This exercises the walker path.
func TestF8_LifecycleProviderUsageReachesSQLiteWithoutManualRecord(t *testing.T) {
	engine := newLifecycleEngine(t)
	ct, err := cost.NewCostTracker(filepath.Join(t.TempDir(), "cost.db"))
	if err != nil {
		t.Fatalf("NewCostTracker: %v", err)
	}
	defer ct.Close()
	engine.SetCostTracker(ct)

	final := lifecycleFinal("ok")
	final.PromptTokens = 1000
	final.CompletionTokens = 100
	final.CacheWriteTokens = 200
	final.CacheReadTokens = 600
	p := &lifecycleProvider{script: []*schemas.ProviderResponse{
		lifecycleToolCall("f8-artifact.txt"),
		final,
	}}
	wireLifecycleProvider(t, engine, p)

	taskID, err := engine.Submit([]schemas.StepInput{
		{ID: "s1", RoleID: "worker", Task: "produce the F8 artifact"},
		{ID: "s2", RoleID: "worker", Task: "confirm the F8 artifact", DependsOn: []string{"s1"}},
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	st, ok := engine.WaitTask(ctx, taskID, 30*time.Second, "full")
	if !ok {
		t.Fatal("WaitTask returned not-found")
	}
	if got := st["status"]; got != "completed" {
		t.Fatalf("graph status = %v, want completed; full=%v", got, st)
	}

	var input, output, cacheWrite, cacheRead int
	if err := ct.DB().QueryRow(
		`SELECT input_tokens, output_tokens, cache_write_tokens, cache_read_tokens
		 FROM cost_records WHERE task_id = ? AND step_id = ?`, taskID, "s1",
	).Scan(&input, &output, &cacheWrite, &cacheRead); err != nil {
		t.Fatalf("query production ledger row: %v", err)
	}
	if input != 1000 || output != 100 || cacheWrite != 200 || cacheRead != 600 {
		t.Fatalf("ledger usage = input %d output %d cache-write %d cache-read %d, want 1000/100/200/600",
			input, output, cacheWrite, cacheRead)
	}
}

// Regression for ENGINE_EVAL_VALIDATION_PLAN-2026-11-27.md §F8: a real v1
// smoke made two provider calls (2392 + 2543 tokens), but SQLite recorded only
// the final call. Usage must accumulate across every spawn turn.
func TestF8_MultiTurnProviderUsageAccumulatesInSQLite(t *testing.T) {
	engine := newLifecycleEngine(t)
	ct, err := cost.NewCostTracker(filepath.Join(t.TempDir(), "cost.db"))
	if err != nil {
		t.Fatalf("NewCostTracker: %v", err)
	}
	defer ct.Close()
	engine.SetCostTracker(ct)

	first := lifecycleToolCall("f8-multiturn-artifact.txt")
	first.PromptTokens = 300
	first.CompletionTokens = 20
	first.CacheWriteTokens = 40
	first.CacheReadTokens = 80
	final := lifecycleFinal("ok")
	final.PromptTokens = 1000
	final.CompletionTokens = 100
	final.CacheWriteTokens = 200
	final.CacheReadTokens = 600
	p := &lifecycleProvider{script: []*schemas.ProviderResponse{first, final}}
	wireLifecycleProvider(t, engine, p)

	taskID, err := engine.Submit([]schemas.StepInput{
		{ID: "s1", RoleID: "worker", Task: "produce the F8 multi-turn artifact"},
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	st, ok := engine.WaitTask(ctx, taskID, 30*time.Second, "full")
	if !ok {
		t.Fatal("WaitTask returned not-found")
	}
	if got := st["status"]; got != "completed" {
		t.Fatalf("graph status = %v, want completed; full=%v", got, st)
	}

	var input, output, cacheWrite, cacheRead int
	if err := ct.DB().QueryRow(
		`SELECT input_tokens, output_tokens, cache_write_tokens, cache_read_tokens
		 FROM cost_records WHERE task_id = ? AND step_id = ?`, taskID, "s1",
	).Scan(&input, &output, &cacheWrite, &cacheRead); err != nil {
		t.Fatalf("query production ledger row: %v", err)
	}
	if input != 1300 || output != 120 || cacheWrite != 240 || cacheRead != 680 {
		t.Fatalf("ledger usage = input %d output %d cache-write %d cache-read %d, want 1300/120/240/680",
			input, output, cacheWrite, cacheRead)
	}
}

// Regression for ENGINE_EVAL_VALIDATION_PLAN-2026-11-27.md §F8: the single-step
// smart-route path used to bypass handleStepSuccess, so real provider usage was
// never written to the production ledger.
func TestF8_SingleStepProviderUsageReachesSQLiteWithoutManualRecord(t *testing.T) {
	engine := newLifecycleEngine(t)
	ct, err := cost.NewCostTracker(filepath.Join(t.TempDir(), "cost.db"))
	if err != nil {
		t.Fatalf("NewCostTracker: %v", err)
	}
	defer ct.Close()
	engine.SetCostTracker(ct)

	final := lifecycleFinal("ok")
	final.PromptTokens = 1000
	final.CompletionTokens = 100
	final.CacheWriteTokens = 200
	final.CacheReadTokens = 600
	p := &lifecycleProvider{script: []*schemas.ProviderResponse{
		lifecycleToolCall("f8-single-artifact.txt"),
		final,
	}}
	wireLifecycleProvider(t, engine, p)

	taskID, err := engine.Submit([]schemas.StepInput{
		{ID: "s1", RoleID: "worker", Task: "produce the F8 single-step artifact"},
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	st, ok := engine.WaitTask(ctx, taskID, 30*time.Second, "full")
	if !ok {
		t.Fatal("WaitTask returned not-found")
	}
	if got := st["status"]; got != "completed" {
		t.Fatalf("graph status = %v, want completed; full=%v", got, st)
	}

	var input, output, cacheWrite, cacheRead int
	if err := ct.DB().QueryRow(
		`SELECT input_tokens, output_tokens, cache_write_tokens, cache_read_tokens
		 FROM cost_records WHERE task_id = ? AND step_id = ?`, taskID, "s1",
	).Scan(&input, &output, &cacheWrite, &cacheRead); err != nil {
		t.Fatalf("query production ledger row: %v", err)
	}
	if input != 1000 || output != 100 || cacheWrite != 200 || cacheRead != 600 {
		t.Fatalf("ledger usage = input %d output %d cache-write %d cache-read %d, want 1000/100/200/600",
			input, output, cacheWrite, cacheRead)
	}
}
