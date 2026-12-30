package core

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/daybeam/vortex/core/obs"
	"github.com/daybeam/vortex/schemas"
	"github.com/daybeam/vortex/store"
)

type ScheduleManager struct {
	Mu               sync.RWMutex
	scheduler        OrchestrationEngine
	expStore         store.IExperienceStore
	scheduleStore    *store.ScheduleStore
	logger           *obs.Logger
	stopChan         chan struct{}
	stopOnce         sync.Once
	lastLoaded       time.Time
	wg               sync.WaitGroup // audit M8: track all goroutines
	httpClient       *http.Client   // injectable for tests; defaults to http.DefaultClient
	sessionDeliverer SessionDeliverer
	deliveryOutbox   store.IChatOutbox
	taskRegistry     store.TaskRegistry
	runHistory       store.IScheduleRunHistoryBackend // nil = history writer unavailable (file mode / tests)
	lifecycleCtx     context.Context                  // audit FIX 2026-11-24: derive monitor ctx from engine lifecycle
}

func NewScheduleManager(
	s OrchestrationEngine,
	es store.IExperienceStore,
	ss *store.ScheduleStore,
	logger *obs.Logger,
) *ScheduleManager {
	return &ScheduleManager{
		scheduler:     s,
		expStore:      es,
		scheduleStore: ss,
		logger:        logger,
		stopChan:      make(chan struct{}),
		httpClient:    http.DefaultClient,
	}
}

func (sm *ScheduleManager) SetSessionDeliverer(d SessionDeliverer) {
	sm.sessionDeliverer = d
}

// SetRunHistoryStore wires the per-run history backend. Nil-safe: without it
// schedule triggering behaves exactly as before, only no history is recorded.
func (sm *ScheduleManager) SetRunHistoryStore(h store.IScheduleRunHistoryBackend) {
	sm.runHistory = h
}

// SetLifecycleCtx wires the engine's lifecycle context so monitor goroutines
// derive from it instead of context.Background(). When set, the cancel-propagator
// goroutine is eliminated (one fewer goroutine per scheduled task), and monitor
// goroutines exit promptly when the engine shuts down — even if Stop() hasn't
// been called yet. Nil-safe: when unset, the legacy context.Background() +
// cancel-propagator pattern is used (backward compatible).
func (sm *ScheduleManager) SetLifecycleCtx(ctx context.Context) {
	sm.lifecycleCtx = ctx
}

func (sm *ScheduleManager) Start() {
	// audit FIX (2026-11-21): clean up stale lock files from a previous
	// process crash. Without this, a crashed process can block scheduled
	// tasks from running until the 24-hour cleanup window expires.
	sm.cleanupLocks()

	if sm.deliveryOutbox != nil {
		sm.wg.Add(1)
		go func() {
			defer sm.wg.Done()
			sm.deliveryLoop()
		}()
	}

	sm.wg.Add(1)
	go func() {
		defer sm.wg.Done()
		defer func() {
			if r := recover(); r != nil {
				log.Printf("PANIC in ScheduleManager.loop: %v\n%s", r, debug.Stack())
			}
		}()
		sm.loop()
	}()
}

func (sm *ScheduleManager) Stop() {
	sm.stopOnce.Do(func() { close(sm.stopChan) })
	sm.wg.Wait() // audit M8: wait for loop, trigger, and monitor goroutines
}

func (sm *ScheduleManager) loop() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-sm.stopChan:
			return
		case <-ticker.C:
			sm.scan()
		}
	}
}

// scheduleRunStaleAfter is the residue-convergence threshold, NOT a task
// timeout: 24h is deliberately generous so a legitimately long-running task is
// never judged here. This is only a fallback for rows whose monitor disappeared
// (process crash / lost goroutine) after the schedule triggered the task.
const scheduleRunStaleAfter = 24 * time.Hour

// convergeStaleRuns runs on the existing 30s scan tick. It only touches the
// history rows, never the task itself. Finish keeps its status='running' guard,
// so repeated passes are idempotent and a late real result cannot be replaced.
func (sm *ScheduleManager) convergeStaleRuns(now time.Time) {
	if sm.runHistory == nil {
		return
	}
	cutoff := now.Add(-scheduleRunStaleAfter)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// List's To filter is started_at <= cutoff (inclusive); IncludeAll avoids
	// owner scoping because this is a process-wide residue sweep.
	records, _, err := sm.runHistory.List(ctx, store.ScheduleRunHistoryFilter{
		Status:     schemas.ScheduleRunStatusRunning,
		To:         &cutoff,
		IncludeAll: true,
		Limit:      200,
		Offset:     0,
	})
	if err != nil {
		sm.logger.Log("schedule_run_history_stale_converge_failed", "", "", map[string]any{"error": err.Error()})
		return
	}
	for _, rec := range records {
		sm.finishRun(rec.ID, schemas.ScheduleRunStatusTimeout, "stale running run converged", "", now)
	}
}

func (sm *ScheduleManager) scan() {
	// 1. Check for file updates (mtime)
	sm.checkReload()
	now := time.Now()

	// 2. Cleanup old locks occasionally
	if now.Sub(sm.lastLoaded).Minutes() > 60 {
		sm.cleanupLocks()
	}

	// 2b. Converge stale history rows on the same 30s tick.
	sm.convergeStaleRuns(now)

	// 3. Scan and trigger
	schedules := sm.scheduleStore.List()

	for _, s := range schedules {
		if s.Status != schemas.ScheduleActive {
			continue
		}

		if !s.NextRun.IsZero() && now.After(s.NextRun) {
			// Acquire distributed lock before triggering
			if sm.acquireLock(s.ID, s.NextRun) {
				sm.wg.Add(1)
				go func() {
					defer sm.wg.Done()
					defer func() {
						if r := recover(); r != nil {
							log.Printf("PANIC in ScheduleManager.trigger: %v\n%s", r, debug.Stack())
						}
					}()
					sm.trigger(s)
				}()
			} else {
				// Log collision/skip on debug level or similar
				sm.logger.Log("schedule_lock_skip", "", "", map[string]any{
					"schedule_id": s.ID,
					"reason":      "locked_by_another_instance",
				})

				// Optional: update local NextRun to match store to avoid repeated attempts
				// while another instance is working.
				latest := sm.scheduleStore.Get(s.ID)
				if latest != nil {
					s.NextRun = latest.NextRun
				}
			}
		}
	}
}

func (sm *ScheduleManager) acquireLock(id string, timestamp time.Time) bool {
	lockDir := filepath.Join(filepath.Dir(sm.scheduleStore.GetPath()), "locks")
	_ = os.MkdirAll(lockDir, 0755)

	// Format: schedule_{ID}_{YYYYMMDDHHMM}.lock
	// Use the scheduled time, not current time, to ensure all pods agree on the same lock key
	lockName := fmt.Sprintf("schedule_%s_%s.lock", id, timestamp.Format("200601021504"))
	lockPath := filepath.Join(lockDir, lockName)

	// O_EXCL ensures atomic creation. If file exists, OpenFile fails.
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if err != nil {
		return false
	}
	defer f.Close()

	// Write owner info for audit (pod name if available). audit L-LOW-1: log write
	// failure — the lock still works (file existence is the mechanism), but the
	// audit trail (owner, acquisition time) is lost if the write fails.
	owner := os.Getenv("POD_NAME")
	if owner == "" {
		owner, _ = os.Hostname()
	}
	if _, err := f.WriteString(fmt.Sprintf("Owner: %s\nAcquired: %s", owner, time.Now().Format(time.RFC3339))); err != nil {
		log.Printf("[schedule] lock metadata write failed for %s: %v", lockPath, err)
	}

	return true
}

func (sm *ScheduleManager) cleanupLocks() {
	lockDir := filepath.Join(filepath.Dir(sm.scheduleStore.GetPath()), "locks")
	entries, err := os.ReadDir(lockDir)
	if err != nil {
		return
	}

	cutoff := time.Now().Add(-24 * time.Hour)
	for _, entry := range entries {
		info, err := entry.Info()
		if err == nil && info.ModTime().Before(cutoff) {
			_ = os.Remove(filepath.Join(lockDir, entry.Name()))
		}
	}
}

func (sm *ScheduleManager) checkReload() {
	info, err := os.Stat(sm.scheduleStore.GetPath())
	if err != nil {
		return
	}

	if info.ModTime().After(sm.lastLoaded) {
		sm.scheduleStore.Reload()
		sm.lastLoaded = info.ModTime()
		sm.logger.Log("schedules_reloaded", "", "", map[string]any{
			"mtime": info.ModTime(),
		})
	}
}

// trigger is the automatic path used by scan() when a schedule's NextRun is
// due. It delegates to submitAndTrack and deliberately discards the result —
// the auto loop should never block on a single schedule.
func (sm *ScheduleManager) trigger(s *schemas.Schedule) {
	_, _ = sm.submitAndTrack(s, "schedule_triggered")
}

// RunNow triggers a schedule immediately (manual run from the UI), outside its
// cron/interval window. It works for any persisted schedule regardless of its
// current Status (paused schedules can still be run on demand). It returns the
// submitted task ID, or an error if the schedule does not exist or the
// submission failed.
func (sm *ScheduleManager) RunNow(id string) (string, error) {
	s := sm.scheduleStore.Get(id)
	if s == nil {
		return "", fmt.Errorf("schedule not found: %s", id)
	}
	return sm.submitAndTrack(s, "schedule_manual_trigger")
}

// RunNowForOwner authorizes a manual run before loading the schedule.
func (sm *ScheduleManager) RunNowForOwner(id, ownerID string, includeAll bool) (string, error) {
	s := sm.scheduleStore.GetVisible(id, ownerID, includeAll)
	if s == nil {
		return "", fmt.Errorf("schedule not found: %s", id)
	}
	return sm.submitAndTrack(s, "schedule_manual_trigger")
}

// submitAndTrack submits a schedule's task to the orchestration engine, updates
// the schedule's run ledger (LastRun/RunCount/NextRun/MaxRuns), and spins up
// the completion monitor. It returns the submitted task ID (empty string on
// submission failure). The event name is used for the leading audit log so
// callers can distinguish automatic (schedule_triggered) from manual
// (schedule_manual_trigger) runs.
func (sm *ScheduleManager) submitAndTrack(s *schemas.Schedule, event string) (string, error) {
	sm.logger.Log(obs.EventType(event), "", "", map[string]any{
		"schedule_id":   s.ID,
		"schedule_name": s.Name,
	})

	// The persisted creator tier is authoritative. Ownerless legacy schedules
	// retain the old admin behavior; an ordinary owner's schedule must never
	// gain admin privileges merely because the scanner runs it.
	for i := range s.TaskInputs {
		s.TaskInputs[i].SubmitterIsAdmin = s.OwnerID == "" || s.SubmitterIsAdmin
		if s.Deliver.Mode != "" {
			delivery := scheduleDeliveryFor(s)
			s.TaskInputs[i].Delivery = &delivery
		}
	}
	startedAt := time.Now()
	var taskID string
	var err error
	if owned, ok := sm.scheduler.(interface {
		SubmitOwned([]schemas.StepInput, string) (string, error)
	}); ok && s.OwnerID != "" {
		taskID, err = owned.SubmitOwned(s.TaskInputs, s.OwnerID)
	} else {
		taskID, err = sm.scheduler.Submit(s.TaskInputs)
	}

	// Write the run record BEFORE taking sm.Mu: this is DB I/O and must not run
	// while the manager lock is held. (It used to say "scheduleStore.Set below
	// already is" -- that was the bug: Set is a whole-list JSON write and it no
	// longer runs under the lock either.)
	// History is observational only — a failure never changes trigger behavior.
	var recordID string
	if sm.runHistory != nil {
		rec := &schemas.ScheduleRunRecord{
			ID:         uuid.NewString(),
			ScheduleID: s.ID,
			TaskID:     taskID,
			Trigger:    event,
			OwnerID:    s.OwnerID,
			Status:     schemas.ScheduleRunStatusRunning,
			StartedAt:  startedAt,
		}
		recordID = rec.ID
		if err != nil {
			now := time.Now()
			rec.Status = schemas.ScheduleRunStatusSubmitFailed
			rec.TaskID = ""
			rec.FinishedAt = &now
			rec.DurationMS = now.Sub(startedAt).Milliseconds()
			rec.Error = err.Error()
		}
		if saveErr := sm.runHistory.Save(context.Background(), rec); saveErr != nil {
			sm.logger.Log("schedule_run_history_save_failed", taskID, "", map[string]any{
				"schedule_id": s.ID, "error": saveErr.Error(),
			})
		}
	}

	// sm.Mu serialises the in-memory mutation of this row (LastRun, RunCount,
	// NextRun, Status, ConsecutiveFailures) against a concurrent afterRun for
	// the same row. It does NOT protect the stored schedule -- scheduleStore
	// has its own lock -- and it must never be held across the Set at the end
	// of this function, which serialises the whole schedule list to JSON on
	// disk. Holding it there made every schedule operation in the process wait
	// on one file write. (2026-12-24 review pointed at store/schedule.go's lock
	// count; the store is fine -- one mutex, no ordering hazard. The defect was
	// here and in afterRun, holding this lock across disk and DB I/O.)
	func() {
		defer sm.Mu.Unlock()
		sm.Mu.Lock()

		now := time.Now()
		s.LastRun = &now
		s.RunCount++
		if err != nil {
			s.ConsecutiveFailures++
		}
		// Next-run recompute and the MaxRuns check read RunCount, so they live
		// in the same critical section. calculateNextRun is pure CPU (cron
		// parse), never I/O.
		s.NextRun = sm.calculateNextRun(s)
		if s.MaxRuns > 0 && s.RunCount >= s.MaxRuns {
			s.Status = schemas.ScheduleCompleted
		}
	}()

	if err != nil {
		sm.logger.Log("schedule_submission_failed", "", "", map[string]any{
			"schedule_id": s.ID,
			"error":       err.Error(),
		})
	} else {
		// Monitor for actual completion — tie lifetime to stopChan so
		// shutdown cancels pending monitors (audit finding H1).
		// audit M8: track goroutines with wg so Stop() waits for them.
		// audit FIX 2026-11-24: when lifecycleCtx is set, derive from it
		// directly — the cancel-propagator goroutine is unnecessary because
		// lifecycleCtx cancellation propagates to the derived context. This
		// eliminates one goroutine per scheduled task and ensures prompt
		// exit on engine shutdown even before Stop() is called.
		if sm.lifecycleCtx != nil {
			ctx, cancel := context.WithCancel(sm.lifecycleCtx)
			sm.wg.Add(1)
			go func() {
				defer sm.wg.Done()
				defer cancel()
				defer func() {
					if r := recover(); r != nil {
						log.Printf("PANIC in ScheduleManager.monitorTask: %v\n%s", r, debug.Stack())
					}
				}()
				sm.monitorTask(ctx, taskID, s.ID, recordID, event, startedAt)
			}()
		} else {
			// Legacy path: context.Background() + cancel-propagator (backward compatible)
			ctx, cancel := context.WithCancel(context.Background())
			sm.wg.Add(2)
			go func() {
				defer sm.wg.Done()
				defer func() {
					if r := recover(); r != nil {
						log.Printf("PANIC in ScheduleManager cancel-propagator: %v\n%s", r, debug.Stack())
					}
				}()
				select {
				case <-sm.stopChan:
					cancel()
				case <-ctx.Done():
				}
			}()
			go func() {
				defer sm.wg.Done()
				defer cancel() // audit R-1: unblock the cancel-propagator goroutine when monitor exits
				defer func() {
					if r := recover(); r != nil {
						log.Printf("PANIC in ScheduleManager.monitorTask: %v\n%s", r, debug.Stack())
					}
				}()
				sm.monitorTask(ctx, taskID, s.ID, recordID, event, startedAt)
			}()
		}
	}

	// Outside the lock on purpose: Set serialises the whole schedule list to
	// JSON on disk, and blocking every other schedule operation during that
	// write was the actual defect (see the lock comment above).
	if err := sm.scheduleStore.Set(s); err != nil {
		sm.logger.Log("schedule_persistence_failed", "", "", map[string]any{"schedule_id": s.ID, "error": err.Error()})
	}

	if err != nil {
		return "", err
	}
	return taskID, nil
}

func (sm *ScheduleManager) monitorTask(ctx context.Context, taskID string, scheduleID string, recordID string, trigger string, startedAt time.Time) {
	// trigger/startedAt travel with the monitor so the run record keeps the
	// metadata captured at submit time even if the schedule row changes later.
	_ = trigger
	_ = startedAt

	// Event-driven via WaitTask (uses doneChans internally) with 5s timeout fallback.
	// Eliminates the fixed 5s polling delay — returns immediately when the task
	// signals completion via doneChan.
	for {
		result, ok := sm.scheduler.WaitTask(ctx, taskID, 5*time.Second)
		if !ok {
			status := schemas.ScheduleRunStatusTimeout
			if ctx.Err() != nil {
				status = schemas.ScheduleRunStatusCancelled
			}
			sm.finishRun(recordID, status, "", "", time.Now())
			return
		}
		// F4 (2026-10-30): ToStatusDictView now puts a plain string in the map.
		// It used to store the NAMED type schemas.GraphStatus, so callers wrote
		// `result["status"].(schemas.GraphStatus)` and it worked — but every
		// `.(string)` assertion in the API/monitor layer silently failed, which
		// is what made completed tasks report an empty status over the callback.
		// Accepting both shapes keeps this monitor working whichever side of the
		// conversion a caller sits on. Do not narrow it back to one type: the
		// mismatch is a silent `ok == false`, not a compile error.
		var graphStatus schemas.GraphStatus
		switch v := result["status"].(type) {
		case string:
			graphStatus = schemas.GraphStatus(v)
		case schemas.GraphStatus:
			graphStatus = v
		default:
			// Status missing or wrong type — skip this iteration safely
			// audit P-8-sibling: use NewTimer + Stop instead of time.After to avoid timer leak.
			timer := time.NewTimer(5 * time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			continue
		}
		succeeded := graphStatus == schemas.GraphCompleted || graphStatus == schemas.GraphCompletedWithSkips
		if succeeded || graphStatus == schemas.GraphFailed {
			result["task_id"] = taskID
			status := schemas.ScheduleRunStatusFailed
			errText := ""
			if succeeded {
				status = schemas.ScheduleRunStatusCompleted
			} else if v, exists := result["error"]; exists && v != nil {
				if s, ok := v.(string); ok {
					errText = s
				} else {
					errText = fmt.Sprint(v)
				}
			}
			// Finish must precede delivery: a webhook that hangs must not leave
			// the run stuck in "running" forever.
			sm.finishRun(recordID, status, errText, summarizeScheduleResult(result), time.Now())

			if sched := sm.scheduleStore.Get(scheduleID); sched != nil {
				var deliveryErr error
				if sm.deliveryOutbox != nil && sched.Deliver.Mode != "" {
					deliveryErr = sm.QueueCompletedDelivery(scheduleDeliveryFor(sched), taskID, result)
				} else {
					deliveryErr = sm.deliverResult(ctx, sched, result)
				}
				if deliveryErr != nil {
					sm.logger.Log("schedule_delivery_failed", "", "", map[string]any{
						"schedule_id": sched.ID, "task_id": taskID, "error": deliveryErr.Error(),
					})
				}
			}
			sm.afterRun(scheduleID, succeeded)
			return
		}
		// Non-terminal status (GraphRunning with pending decisions or
		// GraphBlocked): WaitTask returns immediately (fast path), so sleep
		// to avoid busy-looping while waiting for a decision to unblock.
		if !succeeded && graphStatus != schemas.GraphFailed {
			// audit P-8-sibling: use NewTimer + Stop instead of time.After.
			timer := time.NewTimer(5 * time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}
}

// finishRun closes a history record. Failures are logged only: history is
// observational and must never alter schedule behavior.
func (sm *ScheduleManager) finishRun(recordID, status, errText, summary string, finishedAt time.Time) {
	if sm.runHistory == nil || recordID == "" {
		return
	}
	if err := sm.runHistory.Finish(context.Background(), recordID, status, errText, summary, finishedAt); err != nil {
		sm.logger.Log("schedule_run_history_finish_failed", "", "", map[string]any{
			"run_id": recordID, "error": err.Error(),
		})
	}
}

// summarizeScheduleResult returns the first non-empty string among the three
// conventional result keys, truncated to 500 runes. It deliberately does NOT
// marshal the whole map: task results can contain webhook URLs and tokens.
func summarizeScheduleResult(result map[string]any) string {
	for _, key := range []string{"result", "output", "summary"} {
		s, _ := result[key].(string)
		if s == "" {
			continue
		}
		runes := []rune(s)
		if len(runes) > 500 {
			return string(runes[:500])
		}
		return s
	}
	return ""
}

func (sm *ScheduleManager) afterRun(scheduleID string, success bool) {
	s := sm.scheduleStore.Get(scheduleID)
	if s == nil {
		return
	}

	// Only the counter mutation is under the lock. Everything each branch then
	// implies -- applyAdaptiveRecovery queries the experience store with a 10s
	// timeout, and Set writes the whole schedule list to disk -- runs outside
	// it. Previously both ran under sm.Mu, so a slow advice query stalled every
	// unrelated schedule operation in the process for up to 10s (found by the
	// 2026-12-24 review; the store it pointed at was innocent).
	sm.Mu.Lock()
	if !success {
		s.ConsecutiveFailures++
	} else {
		s.ConsecutiveFailures = 0
	}
	escalate := !success && s.ConsecutiveFailures >= 3
	sm.Mu.Unlock()

	if escalate {
		sm.applyAdaptiveRecovery(s)
	}
	if err := sm.scheduleStore.Set(s); err != nil {
		sm.logger.Log("schedule_persistence_failed", "", "", map[string]any{"schedule_id": s.ID, "error": err.Error()})
	}
}

func (sm *ScheduleManager) applyAdaptiveRecovery(s *schemas.Schedule) {
	if len(s.TaskInputs) == 0 {
		return
	}

	// Query experience store for advice
	roleID := s.TaskInputs[0].RoleID
	// audit L9: bounded context prevents DB query from hanging on shutdown
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	advice := sm.expStore.QueryRoleAdvice(ctx, roleID)

	if combos, ok := advice["recommended_skill_combos"].([][]string); ok && len(combos) > 0 {
		// Attempt to use the first recommended skill combo for the primary step
		s.TaskInputs[0].AdditionalSkills = combos[0]

		sm.logger.Log("schedule_adaptive_recovery", "", "", map[string]any{
			"schedule_id": s.ID,
			"new_skills":  combos[0],
		})
	}
}

func (sm *ScheduleManager) calculateNextRun(s *schemas.Schedule) time.Time {
	// A `once` row never gets a second occurrence after it runs, even when its
	// run_at window is still ahead of us: this is called from submitAndTrack,
	// and a manual RunNow preview must not leave the scheduled fire armed.
	// schedule.resume reaches the same branch from the other direction, where a
	// future run_at *is* the next window (register O5, decision Q4-1).
	if s.Type == schemas.ScheduleOnce {
		return time.Time{}
	}
	now := time.Now()
	next, err := ScheduleNextRunAfter(s, now)
	if err != nil {
		sm.logger.Log("schedule_config_error", "", "", map[string]any{
			"schedule_id": s.ID,
			"error":       err.Error(),
		})
		if s.Type == schemas.ScheduleCron {
			return now.Add(24 * time.Hour) // Fallback
		}
		return time.Time{}
	}
	return next
}
