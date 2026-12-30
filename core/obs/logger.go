package obs

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/daybeam/vortex/config"
	"github.com/daybeam/vortex/pkg/bootmetrics"
	"github.com/daybeam/vortex/pkg/observability"
)

type EventType string

const (
	EventTaskSubmitted EventType = "task_submitted"
	EventStepStarted   EventType = "step_started"
	EventStepCompleted EventType = "step_completed"
	EventStepPartial   EventType = "step_partial"
	EventStepFailed    EventType = "step_failed"
	EventStepRetrying  EventType = "step_retrying"
	EventRoleMissing   EventType = "role_missing"
	EventRateLimited   EventType = "rate_limited"
	// EventContractFileMissing is emitted when a step declares an
	// `output_contract.path` that cannot be resolved on disk (or cannot be
	// resolved at all, because the graph carries no workspace root). It exists
	// because "registered nothing" and "declared a deliverable that is absent"
	// are different facts about a run, and `output_files: []` cannot tell them
	// apart. Emitted as a plain string literal until 2026-11-22, which put the
	// Go identifier rather than a snake_case event name on the wire.
	EventContractFileMissing EventType = "contract_file_missing"
	EventDecisionRequired    EventType = "decision_required"
	EventDecisionSubmitted   EventType = "decision_submitted"
	// EventDecisionAutoResolved is emitted when NonInteractive mode auto-selects
	// a conservative default for a decision that would otherwise block forever.
	// ADDED (2026-10-02, E5).
	EventDecisionAutoResolved EventType = "decision_auto_resolved"
	// EventDecisionAwaitingHuman is emitted when NonInteractive mode has NO safe
	// automatic answer for a decision type (rewrite_dag needs a plan payload,
	// input_required has a synchronous waiter) and therefore deliberately waits
	// for a human. Without it the only symptom is a 24h stale timeout, which
	// reads like a hang with no explanation.
	// ADDED (2026-12-20, P2-2 Part 3 item 7).
	EventDecisionAwaitingHuman EventType = "decision_awaiting_human"
	// EventMountPolicyRejected is emitted when the submitter-tier mount gate
	// refuses a role because one of its bound MCPs is not mountable at this
	// tier. The public error message is deliberately vague (admin-hiding: the
	// caller must not learn which MCP is privileged), so WITHOUT this event the
	// operator sees only `role %q is not available to non-admin submitters` and
	// cannot tell which MCP or which policy caused it. That ambiguity is what
	// made the 2026-10-26 AppWorld wedge take hours instead of minutes.
	// ADDED (2026-10-26).
	EventMountPolicyRejected EventType = "mount_policy_rejected"

	// ── Task lease (2026-12-22, docs/plan/FRONTIER_GRILLING_LEASE_GLOSSARY.md §3) ──
	//
	// The lease is the time-bounded half of task ownership: the fence stops a
	// second instance from WRITING a task, the lease stops it from RUNNING one.
	// These five events are also the tuning surface — there is no numeric metric
	// endpoint in this repo, so an operator tunes the TTL/heartbeat by counting
	// them: task_lease_expired should be ~0 (non-zero ⇒ TTL too short or
	// instances dying mid-task), task_lease_renew_failed ⇒ heartbeat too tight or
	// the DB stalling, task_lease_held_elsewhere ⇒ two machines long-contending
	// for the same tasks (that is an HA question, not a TTL one).
	EventTaskLeaseAcquired         EventType = "task_lease_acquired"
	EventTaskLeaseExpired          EventType = "task_lease_expired"
	EventTaskLeaseRenewFailed      EventType = "task_lease_renew_failed"
	EventTaskLeaseHeldElsewhere    EventType = "task_lease_held_elsewhere"
	EventTaskLeaseIdentityConflict EventType = "task_lease_identity_conflict"
	// EventCoreToolRefused is emitted when a core tool call is refused at
	// dispatch by the Role.CoreTools policy (spawner_tool_exec.go). The
	// refusal is an AUTHORIZATION outcome, not a tool-selection failure:
	// the model named a real tool that exists but the role is not permitted
	// to use it. Without this event the denial is only a
	// orchestrator.calls.core_tool_refused metric and invisible in the audit
	// stream — so "authorization held" cannot be counted separately from
	// "model picked a tool it does not have" (the audit split skilder,
	// arXiv 2609.28693, uses for its zero-violation claim; same rationale as
	// EventMountPolicyRejected above: the wire error is role-generic, the
	// event carries the specifics). ADDED (2026-12-13).
	EventCoreToolRefused EventType = "core_tool_refused"
	// EventSubsystemTierDenied is emitted when the volatile-promoter tier
	// gate (promoter.go) refuses a subsystem action for a public-tier
	// caller. Same audit-split rationale as EventCoreToolRefused: the error
	// goes back to the model as a tool result, but the denial must also be
	// countable in the audit stream as an authorization outcome.
	// ADDED (2026-12-13).
	EventSubsystemTierDenied     EventType = "subsystem_tier_denied"
	EventTaskCompleted           EventType = "task_completed"
	EventTaskFailed              EventType = "task_failed"
	EventTaskSuspended           EventType = "task_suspended"
	EventTaskResumed             EventType = "task_resumed"
	EventProviderCallStarted     EventType = "provider_call_started"
	EventProviderFallback        EventType = "provider_fallback"
	EventSwarmWatchdogTriggered  EventType = "swarm_watchdog_triggered"
	EventAdminFileDeployed       EventType = "admin_file_deployed"
	EventRoleSynthesisSuppressed EventType = "RoleSynthesisSuppressed"
	EventUISuspendRequested      EventType = "ui_suspend_requested"
	EventProviderCooldownSkip    EventType = "provider_cooldown_skip"
	EventProviderRecovered       EventType = "provider_recovered"
	EventRateLimitWaitStarted    EventType = "rate_limit_wait_started"
	EventRateLimitWaitCompleted  EventType = "rate_limit_wait_completed"
	EventRateLimitWaitFailed     EventType = "rate_limit_wait_failed"
	EventToolCall                EventType = "tool_call"
	// EventContextComposed is emitted once per PromptAssembler.Build with the
	// composition receipt: which knowledge blocks (category, tier, token cost,
	// content digest, source IDs) entered this step's system prompt, computed
	// from the post-fold post-budget blocks. The receipt is an integrity /
	// attribution record only — it does not prove the model attended to any
	// block or that any answer is correct (CCR semantics absorbed from Knolo).
	// Without it, Warm-tier retrieval identities (experience NodeIDs,
	// precedent IDs) are lost inside Build and "was this feature's context
	// actually injected" is unauditable after the fact — the exact gap the
	// feature_validation trigger layer (orchestrator_signals_joinable=false)
	// already flagged. ADDED (2026-12-20).
	EventContextComposed       EventType = "context_composed"
	EventToolPromoted          EventType = "tool_promoted"
	EventHumanApprovalAttached EventType = "human_approval_attached"
	EventFallbackActivated     EventType = "fallback_activated"
	// Context-compression events (Iron Rule 51, 2026-10-27). These were string
	// literals at the call site, which violated the "event names are a schema"
	// rule (Iron Rule 29). The three legacy names keep their original PascalCase wire
	// values so existing dashboards / judges do not silently break (Iron Rule 24);
	// the new skipped event uses snake_case, which is the table convention.
	EventContextCompressed           EventType = "EventContextCompressed"
	EventContextCompressRetrySuccess EventType = "EventContextCompressRetrySuccess"
	EventContextCompressRetryFailed  EventType = "EventContextCompressRetryFailed"
	EventContextCompressSkipped      EventType = "context_compress_skipped"
	EventMCPDegraded                 EventType = "mcp_degraded"
	// MCP lifecycle (up/down). Emitted via logger.Log, which also publishes to
	// DefaultBus, so an admin NotificationRoute can trigger on these names.
	// Normalized from raw string literals (2026-10-23); previously the bus
	// event type was the literal "EventMCPClientFailed" etc., which no route
	// could predict.
	EventMCPOnline              EventType = "mcp_online"               // handshake + tools/list succeeded
	EventMCPOffline             EventType = "mcp_offline"              // the MCP client failed to start
	EventMCPDiscoveryFailed     EventType = "mcp_discovery_failed"     // tools/list failed
	EventStepDeprecated         EventType = "step_deprecated"          // ADDED (2026-09-07): DAG surgery
	EventStepInjected           EventType = "step_injected"            // ADDED (2026-09-07): DAG surgery
	EventAutonomousStepSpawned  EventType = "autonomous_step_spawned"  // ASAE (ADDED 2026-09-09)
	EventDynamicRubricGen       EventType = "dynamic_rubric_gen"       // Phase 2 (ADDED 2026-09-09)
	EventCacheInefficiency      EventType = "cache_inefficiency"       // Cost governance (ADDED 2026-09-14)
	EventBudgetPredictExceed    EventType = "budget_predict_exceed"    // Cost governance (ADDED 2026-09-14)
	EventBehaviorDeviation      EventType = "behavior_deviation"       // Cost governance (ADDED 2026-09-14)
	EventDebateStarted          EventType = "debate_started"           // Cross-family debate (ADDED 2026-09-14)
	EventDebateCritiqueReceived EventType = "debate_critique_received" // Cross-family debate (ADDED 2026-09-14)
	EventDebateConcluded        EventType = "debate_concluded"         // Cross-family debate (ADDED 2026-09-14)
	EventHTTPRequest            EventType = "http_request"             // HTTP observability (ADDED 2026-10-03)
	EventOutputTruncated        EventType = "output_truncated"         // Response cut off by output cap (ADDED 2026-10-20)
	// EventIntentShiftBranch (ADDED 2026-10-25): the context tree branched
	// because a step's cached embedding drifted from the current node's
	// (semantic) or the model self-reported a "new task" (heuristic).
	// Detail: mode ("semantic"|"heuristic"), drift_score (-1 when heuristic),
	// threshold, parent_node, new_node_id. See
	// docs/completed/2026-10-26/CONTEXT_TREE_INTENT_SHIFT_BRANCHING_DESIGN.md §3.4 and
	// behavior contract B11.
	EventIntentShiftBranch EventType = "intent_shift_branch"
	// Command execution events (ADDED 2026-11-12): emitted by background
	// run_command goroutines. Webhook routes must opt-in via trigger_on;
	// default routes only cover task_completed/task_failed.
	EventCommandStarted   EventType = "command_started"
	EventCommandCompleted EventType = "command_completed"
	EventCommandTimeout   EventType = "command_timeout"

	EventMCPToolsChanged     EventType = "mcp_tools_changed"
	EventSchemaRotQuarantine EventType = "schema_rot_quarantine"
	EventMCPRestoredStale    EventType = "mcp_restored_stale"
	EventVDACapture          EventType = "vda_capture"
	EventVDAIncluded         EventType = "vda_included_in_next_request"
	EventVerifierResolved    EventType = "verifier_resolved"
	EventACPDialectDetected  EventType = "acp_dialect_detected"
)

type LogEvent struct {
	Event      EventType      `json:"event"`
	TaskID     string         `json:"task_id"`
	StepID     string         `json:"step_id,omitempty"`
	TraceID    string         `json:"trace_id,omitempty"`
	SpanID     string         `json:"span_id,omitempty"`
	Confidence *float64       `json:"confidence,omitempty"`
	Detail     map[string]any `json:"detail,omitempty"`
	TS         float64        `json:"ts"`
}

type Logger struct {
	logDir string
	ch     chan LogEvent
	// flushCh carries Flush barriers to the writer goroutine (see Flush).
	flushCh  chan chan struct{}
	Mu       sync.Mutex
	wg       sync.WaitGroup
	closed   bool
	closedMu sync.RWMutex
	// purgeStop lets Close drain the purge ticker without relying on the
	// caller's ctx: main defers rootCancel after Close (LIFO), so a ctx-only
	// ticker deadlocks wg.Wait.
	purgeStop chan struct{}
	purgeOnce sync.Once
	System    *config.SystemSettings
	// droppedEvents counts log events dropped because the channel was full
	// (audit finding H6 — non-blocking send prevents deadlock under backpressure).
	droppedEvents uint64
	// SSE subscribers (ADDED 2026-09-14): each subscriber gets a copy of events.
	// See docs/completed/2026-09-14/TIME_TRAVEL_AND_OBSERVABILITY_DESIGN.md
	subMu    sync.RWMutex
	subChans []chan LogEvent
	// dirCache tracks directories already created by MkdirAll, avoiding a
	// stat syscall per log event. Only accessed from the writer goroutine.
	dirCache map[string]bool
	// fileSizeCache tracks approximate file sizes for rotation check,
	// avoiding a Stat syscall per log event. Only accessed from the writer goroutine.
	// Capped at maxFileSizeCacheEntries to prevent unbounded growth on long-running
	// servers (one entry per unique task ID). When exceeded, the cache is cleared
	// (safe — it is only an optimization; cleared entries trigger a one-time Stat).
	fileSizeCache           map[string]int64
	maxFileSizeCacheEntries int
}

const defaultMaxFileSizeCacheEntries = 10000

func NewLogger(logDir string, sys *config.SystemSettings) (*Logger, error) {
	if err := os.MkdirAll(logDir, 0755); err != nil {
		return nil, err
	}
	l := &Logger{
		logDir:                  logDir,
		ch:                      make(chan LogEvent, 512),
		flushCh:                 make(chan chan struct{}, 1),
		System:                  sys,
		dirCache:                make(map[string]bool),
		fileSizeCache:           make(map[string]int64),
		maxFileSizeCacheEntries: defaultMaxFileSizeCacheEntries,
		purgeStop:               make(chan struct{}),
	}

	// Purge old logs on startup (keep last 7 days)
	l.PurgeLogs(7)

	l.wg.Add(1)
	go l.writer()
	bootmetrics.Mark("logger")
	return l, nil
}

func (l *Logger) Log(event EventType, taskID, stepID string, detail map[string]any) {
	l.closedMu.RLock()
	if l.closed {
		l.closedMu.RUnlock()
		return
	}
	select {
	case l.ch <- LogEvent{
		Event:  event,
		TaskID: taskID,
		StepID: stepID,
		Detail: detail,
		TS:     float64(time.Now().UnixNano()) / 1e9,
	}:
	default:
		atomic.AddUint64(&l.droppedEvents, 1)
	}
	l.closedMu.RUnlock()
	// Audit L7 / observability: also broadcast to the global EventBus so
	// fire-and-forget subscribers (webhook_notifier, chat callback, audit
	// sinks) see every state transition, not just the handful that the
	// scheduler calls s.publishEvent for explicitly. DefaultBus lives in this
	// package, so it is directly reachable. Publish is called after
	// releasing closedMu to avoid holding the logger's read lock during
	// subscriber callbacks (which could call logger.Close and deadlock).
	// Events without a TaskID are skipped to avoid noise for internal
	// logging.
	if taskID != "" {
		DefaultBus.Publish(NewAgentEvent(taskID, stepID, string(event), detail))
	}
}

func (l *Logger) LogCtx(ctx context.Context, event EventType, taskID, stepID string, detail map[string]any) {
	l.closedMu.RLock()
	defer l.closedMu.RUnlock()
	if l.closed {
		return
	}
	select {
	case l.ch <- LogEvent{
		Event:   event,
		TaskID:  taskID,
		StepID:  stepID,
		TraceID: observability.GetTraceID(ctx),
		SpanID:  observability.GetSpanID(ctx),
		Detail:  detail,
		TS:      float64(time.Now().UnixNano()) / 1e9,
	}:
	default:
		atomic.AddUint64(&l.droppedEvents, 1)
	}
}

func (l *Logger) LogWithConfidence(event EventType, taskID, stepID string, confidence float64, detail map[string]any) {
	l.closedMu.RLock()
	defer l.closedMu.RUnlock()
	if l.closed {
		return
	}
	c := confidence
	ev := LogEvent{
		Event:      event,
		TaskID:     taskID,
		StepID:     stepID,
		Confidence: &c,
		Detail:     detail,
		TS:         float64(time.Now().UnixNano()) / 1e9,
	}
	select {
	case l.ch <- ev:
	default:
		atomic.AddUint64(&l.droppedEvents, 1)
	}
}

// DroppedEvents returns the number of log events dropped due to a full channel.
func (l *Logger) DroppedEvents() uint64 {
	return atomic.LoadUint64(&l.droppedEvents)
}

func (l *Logger) Close() {
	l.closedMu.Lock()
	if l.closed {
		l.closedMu.Unlock()
		return
	}
	l.closed = true
	close(l.ch)
	l.closedMu.Unlock()
	l.purgeOnce.Do(func() { close(l.purgeStop) })
	l.wg.Wait()
}

// SubscribeEvents returns a channel that receives a copy of every log event.
// Used by the SSE /api/events endpoint for real-time observability.
// The caller must call UnsubscribeEvents when done to avoid leaks.
func (l *Logger) SubscribeEvents() <-chan LogEvent {
	ch := make(chan LogEvent, 128)
	l.subMu.Lock()
	l.subChans = append(l.subChans, ch)
	l.subMu.Unlock()
	return ch
}

// UnsubscribeEvents removes a subscriber channel and closes it.
func (l *Logger) UnsubscribeEvents(ch <-chan LogEvent) {
	l.subMu.Lock()
	for i, sub := range l.subChans {
		if sub == ch {
			l.subChans = append(l.subChans[:i], l.subChans[i+1:]...)
			close(sub)
			break
		}
	}
	l.subMu.Unlock()
}

func (l *Logger) writer() {
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(os.Stderr, "[logger] goroutine panic: %v\n%s", r, debug.Stack())
		}
	}()
	defer l.wg.Done()
	for {
		select {
		case ev, ok := <-l.ch:
			if !ok {
				return
			}
			l.write(ev)
		case done := <-l.flushCh:
			// Drain whatever was already queued before acknowledging, so a
			// caller that logs then Flush then reads sees its own events.
			for {
				select {
				case ev, ok := <-l.ch:
					if !ok {
						close(done)
						return
					}
					l.write(ev)
				default:
					close(done)
					goto waitNext
				}
			}
		}
	waitNext:
	}
}

// Flush blocks until every event queued before the call has been written to disk.
//
// Log() enqueues to the writer goroutine and returns; a reader that wants to see
// what was just logged (reflection reading the CCR events of the task that just
// finished) needs this barrier first. A nil/closed logger, or one built without
// NewLogger (no writer), returns immediately.
func (l *Logger) Flush() {
	if l == nil || l.flushCh == nil {
		return
	}
	l.closedMu.RLock()
	if l.closed {
		l.closedMu.RUnlock()
		return
	}
	done := make(chan struct{})
	select {
	case l.flushCh <- done:
	default:
		// Another Flush is already in flight; nothing more to wait for.
		l.closedMu.RUnlock()
		return
	}
	l.closedMu.RUnlock()
	<-done
}

// recordFileSizeCacheEntry looks up or inserts a file size cache entry,
// evicting the entire cache if it has grown beyond maxFileSizeCacheEntries.
// Extracted from write() for testability (audit T-1.2).
func (l *Logger) recordFileSizeCacheEntry(path string) int64 {
	cachedSize, hasSize := l.fileSizeCache[path]
	if !hasSize {
		if len(l.fileSizeCache) >= l.maxFileSizeCacheEntries {
			// audit P-MED-8: partial eviction instead of full clear to prevent cache stampede
			i := 0
			for k := range l.fileSizeCache {
				i++
				if i%4 == 0 {
					delete(l.fileSizeCache, k)
				}
			}
		}
		if info, err := os.Stat(path); err == nil {
			cachedSize = info.Size()
		}
		l.fileSizeCache[path] = cachedSize
	}
	return cachedSize
}

func (l *Logger) write(ev LogEvent) {
	// Fan-out to SSE subscribers (non-blocking)
	l.subMu.RLock()
	for _, ch := range l.subChans {
		select {
		case ch <- ev:
		default: // skip if subscriber is slow
		}
	}
	l.subMu.RUnlock()

	date := time.Now().UTC().Format("2006-01-02")
	dir := filepath.Join(l.logDir, date)
	if !l.dirCache[dir] {
		_ = os.MkdirAll(dir, 0755)
		l.dirCache[dir] = true
	}
	// Guard against an empty TaskID: system-level events (cookbook sync,
	// schedule reloads, channel failures) log with task_id="" — without this,
	// fmt.Sprintf("%s.jsonl", "") yields a nameless ".jsonl" file in logDir.
	// Route them to a stable "_system.jsonl" so they stay captured and named.
	taskID := ev.TaskID
	if taskID == "" {
		taskID = "_system"
	}
	path := filepath.Join(dir, fmt.Sprintf("%s.jsonl", taskID))

	// LMP: Size-based rotation (MaxLogSizeMB threshold)
	maxLogSize := int64(100 * 1024 * 1024)
	if l.System != nil && l.System.MaxLogSizeMB > 0 {
		maxLogSize = int64(l.System.MaxLogSizeMB) * 1024 * 1024
	}
	// Use in-memory size tracking instead of os.Stat per log event.
	// Only call Stat on the first write to a file (to sync with any
	// pre-existing content) or when the in-memory size exceeds the threshold.
	cachedSize := l.recordFileSizeCacheEntry(path)
	if cachedSize > maxLogSize {
		l.rotate(path)
		l.fileSizeCache[path] = 0
	}

	// Redact sensitive info before writing (ADDED 2026-08-28)
	ev.Detail = observability.RedactMap(ev.Detail)

	data, err := json.Marshal(ev)
	if err != nil {
		return
	}
	data = append(data, '\n')

	// P-H10 fix: l.Mu is unnecessary here — write() is only called from the
	// single writer goroutine, so there's no concurrent access to fileSizeCache
	// or dirCache. The lock was adding overhead without providing protection.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return
	}
	defer f.Close()
	n, _ := f.Write(data)
	// Update in-memory file size cache for rotation check.
	l.fileSizeCache[path] += int64(n)
}

func (l *Logger) rotate(path string) {
	// P-H10 fix: l.Mu unnecessary — only called from the single writer goroutine.

	// Reset file size cache for the rotated path.
	l.fileSizeCache[path] = 0

	// 1. Try atomic rename with multiple attempts for Windows compatibility
	tmpPath := path + "." + time.Now().Format("150405.000") + ".tmp"
	var renamed bool
	for i := 0; i < 5; i++ {
		if err := os.Rename(path, tmpPath); err == nil {
			renamed = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}

	if !renamed {
		fmt.Fprintf(os.Stderr, "Logger: Failed to rotate log %s (file may be locked)\n", path)
		return
	}

	// 2. async compression to avoid blocking writer goroutine
	// audit M6: track with l.wg so Close() waits for compression to finish
	l.wg.Add(1)
	go func(src, dest string) {
		defer func() {
			if r := recover(); r != nil {
				fmt.Fprintf(os.Stderr, "[logger] goroutine panic: %v\n%s", r, debug.Stack())
			}
		}()
		defer l.wg.Done()
		// use timestamp to prevent overwrite
		timestamp := time.Now().Format("20060102-150405")
		gzPath := fmt.Sprintf("%s.%s.gz", dest, timestamp)

		if err := l.compressFile(src, gzPath); err == nil {
			_ = os.Remove(src)
		} else {
			fmt.Fprintf(os.Stderr, "Logger: Failed to compress rotated log %s: %v\n", src, err)
		}
	}(tmpPath, path)
}

func (l *Logger) compressFile(src, dst string) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()

	gzFile, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer gzFile.Close()

	zw := gzip.NewWriter(gzFile)
	// Check all close errors in the correct order: zw.Close() writes the gzip
	// footer (CRC + size) and must succeed before gzFile.Close() flushes to
	// disk. If either fails (disk full, I/O error), the gzip file is corrupt.
	// The caller deletes the source log on nil return, so propagating the
	// error here prevents permanent log data loss.
	// (audit LE-1: unchecked Close errors → data loss, 2026-10-24)
	if _, err := io.Copy(zw, f); err != nil {
		return err
	}
	if err := zw.Close(); err != nil {
		return err
	}
	// Close gzFile explicitly and check error; defer will be a no-op if already closed.
	if err := gzFile.Close(); err != nil {
		return err
	}
	return nil
}

// ReadTaskLogs returns all log lines for a given task (today's log).
// Supports optional pagination: ReadTaskLogs(taskID, [limit, [offset]])
func (l *Logger) ReadTaskLogs(taskID string, args ...int) ([]map[string]any, error) {
	limit := 0
	offset := 0
	if len(args) > 0 {
		limit = args[0]
	}
	if len(args) > 1 {
		offset = args[1]
	}

	date := time.Now().UTC().Format("2006-01-02")
	path := filepath.Join(l.logDir, date, fmt.Sprintf("%s.jsonl", taskID))

	data, err := os.ReadFile(path)
	if err != nil {
		return []map[string]any{}, nil
	}

	var events []map[string]any
	lines := SplitLines(data)

	// Apply offset
	if offset > 0 {
		if offset >= len(lines) {
			return []map[string]any{}, nil
		}
		lines = lines[offset:]
	}

	// Apply limit
	if limit > 0 && len(lines) > limit {
		lines = lines[:limit]
	}

	for _, line := range lines {
		if len(line) == 0 {
			continue
		}
		var ev map[string]any
		if err := json.Unmarshal(line, &ev); err == nil {
			events = append(events, ev)
		}
	}
	return events, nil
}

// ReadAllLogs reads all log events from a given date's log directory, with
// optional filtering by event_type and task_id. Returns events sorted by
// timestamp descending (newest first). Supports limit/offset pagination.
// If date is empty, defaults to today (UTC).
func (l *Logger) ReadAllLogs(date, eventType, taskID string, limit, offset int) ([]map[string]any, error) {
	if date == "" {
		date = time.Now().UTC().Format("2006-01-02")
	}
	dir := filepath.Join(l.logDir, date)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return []map[string]any{}, nil
	}

	var allEvents []map[string]any
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".jsonl") {
			continue
		}
		// If taskID filter is set, skip files that don't match (except the
		// shared ".jsonl" file which contains events with empty task_id).
		if taskID != "" && entry.Name() != taskID+".jsonl" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			continue
		}
		for _, line := range SplitLines(data) {
			if len(line) == 0 {
				continue
			}
			var ev map[string]any
			if json.Unmarshal(line, &ev) != nil {
				continue
			}
			// Filter by event_type
			if eventType != "" {
				if evEvent, ok := ev["event"].(string); !ok || evEvent != eventType {
					continue
				}
			}
			// Filter by task_id
			if taskID != "" {
				if evTaskID, ok := ev["task_id"].(string); !ok || evTaskID != taskID {
					continue
				}
			}
			allEvents = append(allEvents, ev)
		}
	}

	// Sort by timestamp descending (newest first).
	sort.Slice(allEvents, func(i, j int) bool {
		tsI, _ := allEvents[i]["ts"].(float64)
		tsJ, _ := allEvents[j]["ts"].(float64)
		return tsI > tsJ
	})

	// Apply offset.
	if offset > 0 {
		if offset >= len(allEvents) {
			return []map[string]any{}, nil
		}
		allEvents = allEvents[offset:]
	}

	// Apply limit.
	if limit > 0 && len(allEvents) > limit {
		allEvents = allEvents[:limit]
	}

	return allEvents, nil
}

// SplitLines splits data on '\n' without allocating a copy of each line.
func SplitLines(data []byte) [][]byte {
	var lines [][]byte
	start := 0
	for i, b := range data {
		if b == '\n' {
			lines = append(lines, data[start:i])
			start = i + 1
		}
	}
	if start < len(data) {
		lines = append(lines, data[start:])
	}
	return lines
}

// StartPurgeTicker launches a background goroutine that periodically purges
// old log directories. The interval defaults to 24h. The retention period
// defaults to 7 days (matching the startup purge). Both can be overridden via
// SystemSettings. The goroutine is tracked by l.wg so Close() drains it.
func (l *Logger) StartPurgeTicker(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 24 * time.Hour
	}
	daysToKeep := 7
	if l.System != nil && l.System.LogRetentionDays > 0 {
		daysToKeep = l.System.LogRetentionDays
	}

	l.wg.Add(1)
	go func() {
		defer l.wg.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-l.purgeStop:
				return
			case <-ticker.C:
				l.PurgeLogs(daysToKeep)
			}
		}
	}()
}

// PurgeLogs removes log directories older than daysToKeep.
func (l *Logger) PurgeLogs(daysToKeep int) {
	entries, err := os.ReadDir(l.logDir)
	if err != nil {
		return
	}

	now := time.Now()
	threshold := now.AddDate(0, 0, -daysToKeep)

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}

		// Parse folder name (expecting YYYY-MM-DD)
		t, err := time.Parse("2006-01-02", entry.Name())
		if err != nil {
			continue
		}

		if t.Before(threshold) {
			dirPath := filepath.Join(l.logDir, entry.Name())
			_ = os.RemoveAll(dirPath)
		}
	}
}
