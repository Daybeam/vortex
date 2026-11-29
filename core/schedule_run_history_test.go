package core

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/daybeam/vortex/core/obs"
	"github.com/daybeam/vortex/schemas"
	"github.com/daybeam/vortex/store"
)

type historyFinishCall struct {
	id, status, errText, summary string
	finishedAt                   time.Time
}

// recordingRunHistory is a minimal in-memory backend: it records exactly what
// the manager emits, without reimplementing the SQLite idempotency rule.
type recordingRunHistory struct {
	mu       sync.Mutex
	saved    []schemas.ScheduleRunRecord
	finished []historyFinishCall
}

func (r *recordingRunHistory) Save(_ context.Context, rec *schemas.ScheduleRunRecord) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.saved = append(r.saved, *rec)
	return nil
}

func (r *recordingRunHistory) Finish(_ context.Context, id, status, errText, summary string, finishedAt time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.finished = append(r.finished, historyFinishCall{id, status, errText, summary, finishedAt})
	return nil
}

func (r *recordingRunHistory) List(_ context.Context, _ store.ScheduleRunHistoryFilter) ([]*schemas.ScheduleRunRecord, int, error) {
	return nil, 0, nil
}

func (r *recordingRunHistory) snapshot() ([]schemas.ScheduleRunRecord, []historyFinishCall) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]schemas.ScheduleRunRecord(nil), r.saved...), append([]historyFinishCall(nil), r.finished...)
}

// terminalScheduler embeds the existing failingScheduler stub for the unused
// OrchestrationEngine methods and supplies a submit + immediate terminal result.
type terminalScheduler struct {
	failingScheduler
	taskID string
	status schemas.GraphStatus
	result map[string]any
}

func (s *terminalScheduler) Submit(_ []schemas.StepInput) (string, error) {
	return s.taskID, nil
}

func (s *terminalScheduler) WaitTask(_ context.Context, _ string, _ time.Duration, _ ...string) (map[string]any, bool) {
	return s.result, true
}

func newHistoryTestManager(t *testing.T, scheduler OrchestrationEngine, history store.IScheduleRunHistoryBackend, sch *schemas.Schedule) *ScheduleManager {
	t.Helper()
	logger, err := obs.NewLogger(filepath.Join(t.TempDir(), "logs"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(logger.Close)
	ss := store.NewScheduleStore(filepath.Join(t.TempDir(), "schedules.json"), nil)
	if sch != nil {
		if err := ss.Set(sch); err != nil {
			t.Fatal(err)
		}
	}
	sm := &ScheduleManager{
		scheduler:     scheduler,
		scheduleStore: ss,
		logger:        logger,
		stopChan:      make(chan struct{}),
	}
	sm.SetLifecycleCtx(context.Background())
	sm.SetRunHistoryStore(history)
	return sm
}

func testScheduleForHistory() *schemas.Schedule {
	return &schemas.Schedule{
		ID: "sch-history", Name: "history", Type: schemas.ScheduleInterval,
		Interval: "1h", Status: schemas.ScheduleActive,
		OwnerID: "alice", TaskInputs: []schemas.StepInput{{Task: "work"}},
	}
}

func waitForCalls(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for !cond() {
		select {
		case <-deadline:
			t.Fatal("timeout waiting for schedule history write")
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func TestScheduleRunHistory_SubmitFailureWritesSubmitFailed(t *testing.T) {
	h := &recordingRunHistory{}
	s := testScheduleForHistory()
	sm := newHistoryTestManager(t, &failingScheduler{err: errors.New("submit exploded")}, h, s)

	if _, err := sm.submitAndTrack(s, schemas.ScheduleRunTriggerManual); err == nil {
		t.Fatal("expected submit error")
	}

	saved, finished := h.snapshot()
	if len(saved) != 1 {
		t.Fatalf("saved %d records, want 1", len(saved))
	}
	rec := saved[0]
	if rec.Status != schemas.ScheduleRunStatusSubmitFailed {
		t.Fatalf("status = %q, want submit_failed", rec.Status)
	}
	if rec.ScheduleID != s.ID || rec.OwnerID != "alice" || rec.Trigger != schemas.ScheduleRunTriggerManual {
		t.Fatalf("run metadata wrong: %+v", rec)
	}
	if rec.TaskID != "" || rec.Error != "submit exploded" || rec.FinishedAt == nil {
		t.Fatalf("submit_failed detail wrong: %+v", rec)
	}
	if len(finished) != 0 {
		t.Fatalf("submit failure must not call Finish, got %+v", finished)
	}
}

func TestScheduleRunHistory_SuccessWritesRunningThenFinish(t *testing.T) {
	h := &recordingRunHistory{}
	s := testScheduleForHistory()
	sch := &terminalScheduler{
		failingScheduler: failingScheduler{},
		taskID:           "task-42",
		status:           schemas.GraphCompleted,
		result: map[string]any{
			"status": string(schemas.GraphCompleted),
			"result": "the answer",
		},
	}
	sm := newHistoryTestManager(t, sch, h, s)

	if taskID, err := sm.submitAndTrack(s, schemas.ScheduleRunTriggerScheduled); err != nil || taskID != "task-42" {
		t.Fatalf("submitAndTrack = %q, %v", taskID, err)
	}
	waitForCalls(t, func() bool {
		_, finished := h.snapshot()
		return len(finished) == 1
	})
	sm.wg.Wait()

	saved, finished := h.snapshot()
	if len(saved) != 1 {
		t.Fatalf("saved %d records, want 1", len(saved))
	}
	if saved[0].Status != schemas.ScheduleRunStatusRunning || saved[0].TaskID != "task-42" {
		t.Fatalf("initial record must be running: %+v", saved[0])
	}
	call := finished[0]
	if call.status != schemas.ScheduleRunStatusCompleted || call.summary != "the answer" || call.errText != "" {
		t.Fatalf("Finish call wrong: %+v", call)
	}
}

// Regression for F9/E8 (2026-11-29): completed_with_skips is a terminal graph
// status, but ScheduleManager.monitorTask did not finish or deliver its run.
func TestScheduleRunHistory_CompletedWithSkipsFinishesAndDelivers(t *testing.T) {
	h := &recordingRunHistory{}
	s := testScheduleForHistory()
	s.Deliver = schemas.DeliverTarget{Mode: "session_current", SessionID: "missing", OnMissing: "inbox"}
	sch := &terminalScheduler{
		failingScheduler: failingScheduler{},
		taskID:           "task-skips",
		status:           schemas.GraphCompletedWithSkips,
		result: map[string]any{
			"status": string(schemas.GraphCompletedWithSkips),
			"result": "done with skips",
		},
	}
	sm := newHistoryTestManager(t, sch, h, s)
	db, err := store.InitDB(filepath.Join(t.TempDir(), "delivery.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	sm.SetDeliveryOutbox(store.NewSQLiteChatOutbox(db))
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	sm.monitorTask(ctx, "task-skips", s.ID, "run-skips", schemas.ScheduleRunTriggerManual, time.Now())
	_, finished := h.snapshot()
	if len(finished) != 1 {
		t.Fatalf("finished calls = %d, want 1 for completed_with_skips", len(finished))
	}
	if finished[0].status != schemas.ScheduleRunStatusCompleted || finished[0].summary != "done with skips" {
		t.Fatalf("Finish call wrong: %+v", finished[0])
	}
	if got := deliveryCount(t, db, scheduleSessionKind); got != 1 {
		t.Fatalf("queued session deliveries = %d, want 1", got)
	}
}

func TestScheduleRunHistory_FailedResultRecordsErrorAndSummary(t *testing.T) {
	h := &recordingRunHistory{}
	s := testScheduleForHistory()
	sch := &terminalScheduler{
		failingScheduler: failingScheduler{},
		taskID:           "task-43",
		status:           schemas.GraphFailed,
		result: map[string]any{
			"status":  string(schemas.GraphFailed),
			"error":   "step failed",
			"summary": "partial output",
		},
	}
	sm := newHistoryTestManager(t, sch, h, s)
	_, _ = sm.submitAndTrack(s, schemas.ScheduleRunTriggerManual)
	waitForCalls(t, func() bool {
		_, finished := h.snapshot()
		return len(finished) == 1
	})
	sm.wg.Wait()

	_, finished := h.snapshot()
	if finished[0].status != schemas.ScheduleRunStatusFailed || finished[0].errText != "step failed" || finished[0].summary != "partial output" {
		t.Fatalf("failed Finish call wrong: %+v", finished[0])
	}
}

func TestScheduleRunHistory_CancelDoesNotOverwriteTerminal(t *testing.T) {
	// Use the real backend here so the idempotency guard itself is exercised.
	db, err := store.InitDB(filepath.Join(t.TempDir(), "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	backend := store.NewSQLiteScheduleRunHistoryBackend(db)
	s := testScheduleForHistory()
	sch := &terminalScheduler{
		failingScheduler: failingScheduler{},
		taskID:           "task-44",
		status:           schemas.GraphCompleted,
		result: map[string]any{
			"status": string(schemas.GraphCompleted), "result": "done",
		},
	}
	sm := newHistoryTestManager(t, sch, backend, s)
	_, _ = sm.submitAndTrack(s, schemas.ScheduleRunTriggerScheduled)
	sm.wg.Wait()

	ctx := context.Background()
	items, _, err := backend.List(ctx, store.ScheduleRunHistoryFilter{IncludeAll: true})
	if err != nil || len(items) != 1 {
		t.Fatalf("list = %+v, %v", items, err)
	}
	rec := items[0]
	if rec.Status != schemas.ScheduleRunStatusCompleted {
		t.Fatalf("status = %q, want completed", rec.Status)
	}

	// Simulate shutdown arriving after the terminal result: the monitor's !ok
	// branch writes cancelled, but Finish only updates running rows.
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	sm.monitorTask(cancelledCtx, "task-44", s.ID, rec.ID, rec.Trigger, rec.StartedAt)

	items, _, _ = backend.List(ctx, store.ScheduleRunHistoryFilter{IncludeAll: true})
	if items[0].Status != schemas.ScheduleRunStatusCompleted || items[0].ResultSummary != "done" {
		t.Fatalf("cancel overwrote terminal record: %+v", items[0])
	}
}

func TestScheduleRunHistory_ScanConvergesStaleRows(t *testing.T) {
	db, err := store.InitDB(filepath.Join(t.TempDir(), "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	backend := store.NewSQLiteScheduleRunHistoryBackend(db)

	s := testScheduleForHistory()
	sm := newHistoryTestManager(t, &failingScheduler{err: errors.New("not used")}, backend, s)

	now := time.Now()
	staleStart := now.Add(-25 * time.Hour).Truncate(time.Second)
	freshStart := now.Add(-time.Hour).Truncate(time.Second)
	for _, rec := range []*schemas.ScheduleRunRecord{
		{ID: "stale-run", ScheduleID: s.ID, OwnerID: "alice", Trigger: schemas.ScheduleRunTriggerScheduled,
			Status: schemas.ScheduleRunStatusRunning, StartedAt: staleStart},
		{ID: "fresh-run", ScheduleID: s.ID, OwnerID: "alice", Trigger: schemas.ScheduleRunTriggerScheduled,
			Status: schemas.ScheduleRunStatusRunning, StartedAt: freshStart},
	} {
		if err := backend.Save(context.Background(), rec); err != nil {
			t.Fatal(err)
		}
	}

	getByID := func(id string) *schemas.ScheduleRunRecord {
		items, _, err := backend.List(context.Background(), store.ScheduleRunHistoryFilter{IncludeAll: true})
		if err != nil {
			t.Fatal(err)
		}
		for _, it := range items {
			if it.ID == id {
				return it
			}
		}
		t.Fatalf("record %s missing", id)
		return nil
	}

	// The existing 30s scan tick drives the residue sweep.
	sm.scan()

	stale := getByID("stale-run")
	if stale.Status != schemas.ScheduleRunStatusTimeout ||
		!strings.Contains(stale.Error, "stale running run converged") ||
		stale.FinishedAt == nil || stale.ResultSummary != "" {
		t.Fatalf("stale row not converged: %+v", stale)
	}
	if fresh := getByID("fresh-run"); fresh.Status != schemas.ScheduleRunStatusRunning || fresh.FinishedAt != nil {
		t.Fatalf("recent row must be untouched: %+v", fresh)
	}

	// A second pass must be a no-op: Finish's status='running' guard holds.
	firstFinished := *stale.FinishedAt
	sm.convergeStaleRuns(time.Now())
	staleAgain := getByID("stale-run")
	if staleAgain.Status != schemas.ScheduleRunStatusTimeout || !staleAgain.FinishedAt.Equal(firstFinished) {
		t.Fatalf("second pass changed the converged row: %+v", staleAgain)
	}

	// No backend is a valid file-mode configuration: no-op, no panic.
	nilManager := newHistoryTestManager(t, &failingScheduler{err: errors.New("not used")}, nil, s)
	nilManager.convergeStaleRuns(time.Now())
}

func TestSummarizeScheduleResult(t *testing.T) {
	if got := summarizeScheduleResult(map[string]any{"summary": "s", "result": "r", "output": "o"}); got != "r" {
		t.Fatalf("precedence = %q, want r", got)
	}
	if got := summarizeScheduleResult(map[string]any{"result": "", "output": "o"}); got != "o" {
		t.Fatalf("empty first value = %q, want o", got)
	}
	if got := summarizeScheduleResult(map[string]any{"webhook_url": "https://secret", "token": "abc"}); got != "" {
		t.Fatalf("must not JSON-marshal the map, got %q", got)
	}
	long := strings.Repeat("汉", 600)
	got := summarizeScheduleResult(map[string]any{"result": long, "webhook_url": "https://secret"})
	if len([]rune(got)) != 500 || strings.Contains(got, "secret") {
		t.Fatalf("truncation failed: %d runes", len([]rune(got)))
	}
}
