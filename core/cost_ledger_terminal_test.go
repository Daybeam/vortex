package core

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/daybeam/vortex/config"
	"github.com/daybeam/vortex/core/cost"
	"github.com/daybeam/vortex/providers"
	"github.com/daybeam/vortex/schemas"
)

type terminalLedgerResponse struct {
	resp       *schemas.ProviderResponse
	err        error
	waitCancel bool
	release    <-chan struct{}
}

type terminalLedgerProvider struct {
	mu      sync.Mutex
	calls   int
	script  []terminalLedgerResponse
	started chan int
}

func (p *terminalLedgerProvider) Complete(ctx context.Context, req schemas.CompleteRequest) (*schemas.ProviderResponse, error) {
	return p.StreamComplete(ctx, req, func(string) error { return nil })
}

func (p *terminalLedgerProvider) StreamComplete(ctx context.Context, _ schemas.CompleteRequest, _ func(string) error) (*schemas.ProviderResponse, error) {
	p.mu.Lock()
	p.calls++
	call := p.calls
	p.mu.Unlock()
	if p.started != nil {
		p.started <- call
	}
	step := p.script[(call-1)%len(p.script)]
	if step.waitCancel {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if step.release != nil {
		<-step.release
	}
	return step.resp, step.err
}

func (p *terminalLedgerProvider) Embed(context.Context, string) ([]float32, error) {
	return nil, nil
}

func (p *terminalLedgerProvider) CountTokens(context.Context, string) (int, error) {
	return 0, nil
}

func (p *terminalLedgerProvider) Name() string { return "terminal-ledger" }

func newTerminalLedgerEngine(t *testing.T) (*DirectedEngine, *cost.CostTracker) {
	t.Helper()
	engine := newLifecycleEngine(t)
	ct, err := cost.NewCostTracker(filepath.Join(t.TempDir(), "cost.db"))
	if err != nil {
		t.Fatalf("NewCostTracker: %v", err)
	}
	t.Cleanup(ct.Close)
	engine.SetCostTracker(ct)
	return engine, ct
}

func wireTerminalLedgerProvider(t *testing.T, engine *DirectedEngine, p providers.Provider) {
	t.Helper()
	cfg := &config.ProviderConfig{Provider: "terminal-ledger", BaseURL: "mock://terminal-ledger", Model: "ledger-1"}
	registerSpinProvider(t, cfg, p)
	engine.Mu.Lock()
	engine.registry.Mu.Lock()
	engine.registry.Providers["life"] = cfg
	engine.registry.DefaultProvider = "life"
	if role := engine.registry.Roles["worker"]; role != nil {
		role.Provider = "life"
	}
	engine.registry.Mu.Unlock()
	engine.Mu.Unlock()
}

func ledgerUsage(t *testing.T, ct *cost.CostTracker, taskID, stepID string) (rows, input, output, cacheWrite, cacheRead int) {
	t.Helper()
	rs, err := ct.DB().Query(`SELECT input_tokens, output_tokens, cache_write_tokens, cache_read_tokens
		FROM cost_records WHERE task_id = ? AND step_id = ?`, taskID, stepID)
	if err != nil {
		t.Fatalf("query ledger: %v", err)
	}
	defer rs.Close()
	for rs.Next() {
		var in, out, cw, cr int
		if err := rs.Scan(&in, &out, &cw, &cr); err != nil {
			t.Fatalf("scan ledger: %v", err)
		}
		rows++
		input += in
		output += out
		cacheWrite += cw
		cacheRead += cr
	}
	if err := rs.Err(); err != nil {
		t.Fatalf("iterate ledger: %v", err)
	}
	return
}

func usedToolResponse() *schemas.ProviderResponse {
	resp := lifecycleToolCall("terminal-ledger-artifact.txt")
	resp.PromptTokens = 300
	resp.CompletionTokens = 20
	resp.CacheWriteTokens = 40
	resp.CacheReadTokens = 80
	return resp
}

func usedFinalResponse(status string) *schemas.ProviderResponse {
	resp := lifecycleFinal(status)
	resp.PromptTokens = 1000
	resp.CompletionTokens = 100
	resp.CacheWriteTokens = 200
	resp.CacheReadTokens = 600
	return resp
}

// Regression for ENGINE_EVAL_VALIDATION_PLAN-2026-11-27.md §F8: provider usage
// was recorded only on success, so a failed terminal result silently vanished
// from the SQLite cost ledger.
func TestF8_FailedProviderUsageLedger(t *testing.T) {
	engine, ct := newTerminalLedgerEngine(t)
	wireTerminalLedgerProvider(t, engine, &terminalLedgerProvider{script: []terminalLedgerResponse{
		{resp: usedToolResponse()},
		{resp: usedFinalResponse("failed")},
	}})

	taskID, err := engine.Submit([]schemas.StepInput{{ID: "s1", RoleID: "worker", Task: "produce then fail"}})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	st, ok := engine.WaitTask(ctx, taskID, 10*time.Second, "full")
	if !ok {
		t.Fatal("WaitTask returned not-found")
	}
	if got := st["status"]; got != "failed" {
		t.Fatalf("graph status = %v, want failed; full=%v", got, st)
	}

	rows, in, out, cw, cr := ledgerUsage(t, ct, taskID, "s1")
	if rows != 1 || in != 1300 || out != 120 || cw != 240 || cr != 680 {
		t.Fatalf("failed-step ledger = rows %d usage %d/%d/%d/%d, want 1 and 1300/120/240/680",
			rows, in, out, cw, cr)
	}
}

// Regression for ENGINE_EVAL_VALIDATION_PLAN-2026-11-27.md §F8: cancelling a
// step after a tool round must retain the usage already returned by the provider.
// It also pins the terminal-status contract: smart-route finalization must not
// overwrite the cancellation accepted by CancelTask.
func TestF8_CancelledProviderUsageLedger(t *testing.T) {
	engine, ct := newTerminalLedgerEngine(t)
	started := make(chan int, 2)
	wireTerminalLedgerProvider(t, engine, &terminalLedgerProvider{
		started: started,
		script: []terminalLedgerResponse{
			{resp: usedToolResponse()},
			{waitCancel: true},
		},
	})

	taskID, err := engine.Submit([]schemas.StepInput{{ID: "s1", RoleID: "worker", Task: "produce then wait"}})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	for call := <-started; call != 2; call = <-started {
	}
	if err := engine.CancelTask(taskID); err != nil {
		t.Fatalf("CancelTask: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	st, ok := engine.WaitTask(ctx, taskID, 10*time.Second, "full")
	if !ok {
		t.Fatal("WaitTask returned not-found")
	}
	if got := st["status"]; got != "cancelled" {
		t.Fatalf("graph status = %v, want cancelled; full=%v", got, st)
	}

	rows, in, out, cw, cr := ledgerUsage(t, ct, taskID, "s1")
	if rows != 1 || in != 300 || out != 20 || cw != 40 || cr != 80 {
		t.Fatalf("cancelled-step ledger = rows %d usage %d/%d/%d/%d, want 1 and 300/20/40/80",
			rows, in, out, cw, cr)
	}
}

// Regression for F9_VALIDATION_DEFECT_RECORD.md F8-D29: cancellation accepted
// while a provider call is in flight must remain terminal even if the provider
// ignores the cancelled context and returns a successful result afterwards.
func TestF8_CancelWinsOverLateProviderSuccess(t *testing.T) {
	engine, ct := newTerminalLedgerEngine(t)
	started := make(chan int, 2)
	release := make(chan struct{})
	wireTerminalLedgerProvider(t, engine, &terminalLedgerProvider{
		started: started,
		script: []terminalLedgerResponse{
			{resp: usedToolResponse()},
			{resp: usedFinalResponse("ok"), release: release},
		},
	})

	taskID, err := engine.Submit([]schemas.StepInput{{ID: "s1", RoleID: "worker", Task: "return success after cancellation"}})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	for call := <-started; call != 2; call = <-started {
	}
	if err := engine.CancelTask(taskID); err != nil {
		t.Fatalf("CancelTask: %v", err)
	}
	close(release)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	st, ok := engine.WaitTask(ctx, taskID, 10*time.Second, "full")
	if !ok {
		t.Fatal("WaitTask returned not-found")
	}
	if got := st["status"]; got != "cancelled" {
		t.Fatalf("graph status = %v, want cancelled; full=%v", got, st)
	}

	rows, in, out, cw, cr := ledgerUsage(t, ct, taskID, "s1")
	if rows != 1 || in != 1300 || out != 120 || cw != 240 || cr != 680 {
		t.Fatalf("late-success ledger = rows %d usage %d/%d/%d/%d, want 1 and 1300/120/240/680",
			rows, in, out, cw, cr)
	}
}

// Regression for ENGINE_EVAL_VALIDATION_PLAN-2026-11-27.md §F8: a provider
// allowance error after a successful tool round is terminal, but the earlier
// round still consumed tokens and must be accounted.
func TestF8_BudgetExhaustedProviderUsageLedger(t *testing.T) {
	engine, ct := newTerminalLedgerEngine(t)
	wireTerminalLedgerProvider(t, engine, &terminalLedgerProvider{script: []terminalLedgerResponse{
		{resp: usedToolResponse()},
		{err: &providers.BudgetExhaustedError{Msg: "test allowance exhausted"}},
	}})

	taskID, err := engine.Submit([]schemas.StepInput{{ID: "s1", RoleID: "worker", Task: "produce then exhaust allowance"}})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	st, ok := engine.WaitTask(ctx, taskID, 10*time.Second, "full")
	if !ok {
		t.Fatal("WaitTask returned not-found")
	}
	if got := st["status"]; got != "failed" {
		t.Fatalf("graph status = %v, want failed", got)
	}

	rows, in, out, cw, cr := ledgerUsage(t, ct, taskID, "s1")
	if rows != 1 || in != 300 || out != 20 || cw != 40 || cr != 80 {
		t.Fatalf("budget-exhausted ledger = rows %d usage %d/%d/%d/%d, want 1 and 300/20/40/80",
			rows, in, out, cw, cr)
	}
}

// Regression for ENGINE_EVAL_VALIDATION_PLAN-2026-11-27.md §F8: an empty
// response can still consume prompt tokens. Retrying it must not erase that
// spend when a later candidate succeeds.
func TestF8_EmptyResponseUsageSurvivesRetry(t *testing.T) {
	engine, ct := newTerminalLedgerEngine(t)
	empty := &schemas.ProviderResponse{PromptTokens: 50}
	wireTerminalLedgerProvider(t, engine, &terminalLedgerProvider{script: []terminalLedgerResponse{
		{resp: empty},
		{resp: usedToolResponse()},
		{resp: usedFinalResponse("ok")},
	}})

	taskID, err := engine.Submit([]schemas.StepInput{{ID: "s1", RoleID: "worker", Task: "recover from empty response"}})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	st, ok := engine.WaitTask(ctx, taskID, 15*time.Second, "full")
	if !ok {
		t.Fatal("WaitTask returned not-found")
	}
	if got := st["status"]; got != "completed" {
		t.Fatalf("graph status = %v, want completed; full=%v", got, st)
	}

	rows, in, out, cw, cr := ledgerUsage(t, ct, taskID, "s1")
	if rows != 1 || in != 1350 || out != 120 || cw != 240 || cr != 680 {
		t.Fatalf("empty-retry ledger = rows %d usage %d/%d/%d/%d, want 1 and 1350/120/240/680",
			rows, in, out, cw, cr)
	}
}
