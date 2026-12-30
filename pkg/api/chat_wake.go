package api

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/daybeam/vortex/schemas"
	"github.com/daybeam/vortex/store"
)

// Push actionable task states to the agent.
//
// Three callback subscriptions already existed, but only the terminal one woke
// the model: EventTaskCompleted/Failed called startFollowUpTurn, while
// EventDecisionRequired, the heartbeat events and the step/round progress
// events only did session.AddEvent — which appends to the SSE outbound queue.
// The model's input is built from history + tool results, so an event is not a
// message: the frontend saw "decision_needed" and the agent never did, leaving
// a blocked task with nobody to ask.
//
// What gets pushed is deliberately narrow. A wake costs a turn (2–3 provider
// requests) out of the same budget the sub-agent draws from, so only states
// that cannot resolve themselves qualify: a task waiting on a decision, and a
// terminal failure. Heartbeats and progress stay UI-only.
const (
	// wakeMaxPerTask caps how many non-terminal wakes one task may cause. A
	// task with five blocked steps must not turn a chat session into a log
	// stream; past the cap the event is already in the session for the user to
	// find, and the next user message will surface it.
	wakeMaxPerTask = 3

	// wakeMinInterval is the per-task floor between wakes. Decision gates can
	// fire in bursts (gate + executor for the same decision), and a model that
	// reacts to the first one needs a moment before it can be useful again.
	wakeMinInterval = 30 * time.Second
)

// wakeState is the per-task budget for wakes.
type wakeState struct {
	mu    sync.Mutex
	last  time.Time
	total int
}

// decisionWakeText renders the transient user message for a blocked task.
//
// EventDecisionRequired carries two shapes. The decision gate sends
// {decision_id, type, options}; the max-turns path sends
// {reason, error, retry_count, resume_hint} and no options at all. A renderer
// that only knows the first shape produces an empty instruction for the second,
// which is the more common way a step blocks.
func decisionWakeText(taskID, stepID string, payload map[string]any) string {
	options := stringSlice(payload["options"])
	kind := firstNonEmpty(
		str(payload["type"]),
		str(payload["reason"]),
		"needs_input",
	)
	var b strings.Builder
	fmt.Fprintf(&b, "[System notice] Delegated task %s is blocked and needs the user's decision.\n", taskID)
	if stepID != "" {
		fmt.Fprintf(&b, "Step: %s\n", stepID)
	}
	fmt.Fprintf(&b, "Reason: %s\n", kind)
	if e := str(payload["error"]); e != "" {
		fmt.Fprintf(&b, "Error: %s\n", truncateRunes(e, 300))
	}
	if hint := str(payload["resume_hint"]); hint != "" {
		fmt.Fprintf(&b, "Resume hint: %s\n", truncateRunes(hint, 300))
	}
	if len(options) > 0 {
		fmt.Fprintf(&b, "Options: %s\n", strings.Join(options, ", "))
	}
	b.WriteString("Ask the user which option to take, quoting the options verbatim. ")
	b.WriteString("Do not choose for them, and do not answer the original request with a guess.")
	return b.String()
}

// pendingWakeEntry holds a wake that could not start because a turn was in
// flight. finishTurn reads the queue after the current turn ends and starts a
// follow-up.
//
// reason is the value already normalised for startFollowUpTurnWithTrigger (it
// is "task_done" for a finished task and "wake:<cause>" for a pushed state), so
// the dedupe key built from it matches the one the starter would have used.
type pendingWakeEntry struct {
	taskID string
	reason string
	text   string
	digest string
	// fallback is carried with the entry because a queued wake is delivered later,
	// by a different goroutine, and it can fail there for the same reasons it can
	// fail here (request budget, deadline). Dropping it at enqueue time would
	// reintroduce the silence this queue exists to avoid (wake_fallback.go).
	fallback string
	// declared is the finished task's completion contract, carried through the
	// queue for the same reason fallback is: delivery happens later, in another
	// goroutine, and by then the task outcome that knows the artifact names is
	// gone. Empty for a decision wake — a blocked task has produced nothing to
	// check against.
	declared []string
	// figures is the canonical headline-figure token list, computed at enqueue
	// time from the declared artifacts. Used by the content-suppression check
	// (VORTEX_WAKE_CONTENT_SUPPRESS) to decide whether the previous turn's
	// answer already carries the artifact's headline numbers. Empty for a
	// decision wake — a blocked task has produced nothing to check against.
	figures   []string
	contracts []schemas.ArtifactContract
	// budgeted marks the entries that must pass the per-task wake budget
	// (wakeMaxPerTask / wakeMinInterval). Only pushed state — a blocked task's
	// decision notice — is budgeted; a finished task's result is not, because it
	// is a one-shot deliverable and the budget exists to stop log streams, not
	// to discard results. This is keyed off the caller rather than the reason
	// string on purpose: reading a name is how a new producer ends up silently
	// classified into the wrong policy (chat_write_guard's execute_code blind
	// spot is the same mistake in another file).
	budgeted bool
}

// maxPendingWakes caps the per-session FIFO. The cap exists so a pathological
// producer cannot grow it without bound; it is deliberately far above the
// realistic fan-out (one entry per finished task plus at most wakeMaxPerTask
// decision notices per task). Hitting it is logged, because every dropped entry
// is data the model will never see.
const maxPendingWakes = 8

// wakeQueue is the FIFO of deferred wakes for one session.
//
// It used to be a single slot ("the newest wake replaces the first"), which was
// defensible while decisions were the only producer — the newest decision is
// the most actionable. It is not defensible for task completions: a session
// that finishes two delegated tasks would silently lose the first result, and
// that is the same class of defect as dropping the wake outright.
type wakeQueue struct {
	mu      sync.Mutex
	entries []pendingWakeEntry
}

// push appends unless an equivalent wake is already queued. Returns false when
// the entry was a duplicate or the queue is full.
func (q *wakeQueue) push(e pendingWakeEntry) (duplicate bool, queued bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, cur := range q.entries {
		if cur.taskID == e.taskID && cur.reason == e.reason {
			return true, false
		}
	}
	if len(q.entries) >= maxPendingWakes {
		return false, false
	}
	q.entries = append(q.entries, e)
	return false, true
}

// pushFront puts an entry back at the head: used when delivery lost the race
// for the session and the wake must keep its position.
func (q *wakeQueue) pushFront(e pendingWakeEntry) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.entries = append([]pendingWakeEntry{e}, q.entries...)
}

func (q *wakeQueue) popFront() (pendingWakeEntry, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.entries) == 0 {
		return pendingWakeEntry{}, false
	}
	e := q.entries[0]
	q.entries = q.entries[1:]
	return e, true
}

func (q *wakeQueue) empty() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.entries) == 0
}

// snapshot copies the queue for assertions in tests.
func (q *wakeQueue) snapshot() []pendingWakeEntry {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]pendingWakeEntry, len(q.entries))
	copy(out, q.entries)
	return out
}

// enqueueWake defers one wake for a busy session. Returns true when it was
// queued (or was already queued) — false only when the queue refused it.
func (h *ChatHandler) enqueueWake(sessionID string, e pendingWakeEntry) bool {
	if h == nil || sessionID == "" || e.taskID == "" || e.text == "" {
		logWakeReject(sessionID, e.taskID, "invalid")
		return false
	}
	e.contracts = schemas.CloneArtifactContracts(e.contracts)
	v, _ := h.pendingWake.LoadOrStore(sessionID, &wakeQueue{})
	q, ok := v.(*wakeQueue)
	if !ok {
		logWakeReject(sessionID, e.taskID, "invalid_queue")
		return false
	}
	duplicate, queued := q.push(e)
	if duplicate || queued {
		if queued {
			h.persistWakeEnqueue(sessionID, e)
		}
		return true
	}
	fmt.Fprintf(os.Stderr, "[chat-wake] session=%s task=%s event=reject reject_reason=queue_full queue full (%d); wake dropped\n",
		sessionID, e.taskID, maxPendingWakes)
	return false
}

func logWakeReject(sessionID, taskID, reason string) {
	fmt.Fprintf(os.Stderr, "[chat-wake] session=%s task=%s event=reject reject_reason=%s\n", sessionID, taskID, reason)
}

func wakeDedupeKey(sessionID, taskID, reason string) string {
	return sessionID + "|" + taskID + "|" + reason
}

func contractsToPaths(contracts []schemas.ArtifactContract) []string {
	if len(contracts) == 0 {
		return nil
	}
	out := make([]string, 0, len(contracts))
	for _, c := range contracts {
		out = append(out, c.Path)
	}
	return out
}

func (h *ChatHandler) persistWakeEnqueue(sessionID string, e pendingWakeEntry) {
	if h.WakeStore == nil {
		return
	}
	dedupeKey := wakeDedupeKey(sessionID, e.taskID, e.reason)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := h.WakeStore.EnqueueWake(ctx, store.WakeQueueItem{
		SessionID: sessionID,
		TaskID:    e.taskID,
		Reason:    e.reason,
		Text:      e.text,
		DedupeKey: dedupeKey,
		Payload: store.Wake927Payload{
			Digest:    e.digest,
			Fallback:  e.fallback,
			Declared:  e.declared,
			Figures:   e.figures,
			Contracts: contractsToPaths(e.contracts),
			Budgeted:  e.budgeted,
		},
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "[chat-wake] session=%s task=%s event=persist_error op=enqueue err=%v\n", sessionID, e.taskID, err)
	}
}

func (h *ChatHandler) persistWakeDelivered(sessionID, taskID, reason string) {
	if h.WakeStore == nil {
		return
	}
	dedupeKey := wakeDedupeKey(sessionID, taskID, reason)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := h.WakeStore.MarkWakeDeliveredByDedupeKey(ctx, dedupeKey); err != nil {
		fmt.Fprintf(os.Stderr, "[chat-wake] session=%s task=%s event=persist_error op=deliver err=%v\n", sessionID, taskID, err)
	}
}

func (h *ChatHandler) persistWakeState(taskID string) {
	if h.WakeStore == nil {
		return
	}
	st := h.wakeStateFor(taskID)
	st.mu.Lock()
	total := st.total
	last := st.last
	st.mu.Unlock()
	h.persistWakeStateValues(taskID, total, last)
}

func (h *ChatHandler) persistWakeStateLocked(taskID string, st *wakeState) {
	if h.WakeStore == nil {
		return
	}
	h.persistWakeStateValues(taskID, st.total, st.last)
}

func (h *ChatHandler) persistWakeStateValues(taskID string, total int, last time.Time) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := h.WakeStore.SaveWakeState(ctx, taskID, total, last); err != nil {
		fmt.Fprintf(os.Stderr, "[chat-wake] task=%s event=persist_error op=save_state err=%v\n", taskID, err)
	}
}

// noteTaskConsumed records that the running turn was shown this task's terminal
// state. Cleared when the session's next turn claims the slot, so a marker can
// only ever suppress a wake for the turn that wrote it.
func (h *ChatHandler) noteTaskConsumed(sessionID, taskID string) {
	if h == nil || sessionID == "" || taskID == "" {
		return
	}
	h.consumedTasks.Store(sessionID+"|"+taskID, struct{}{})
}

// takeTaskConsumed consumes the marker: one delivery attempt, one suppression.
func (h *ChatHandler) takeTaskConsumed(sessionID, taskID string) bool {
	if h == nil {
		return false
	}
	_, ok := h.consumedTasks.LoadAndDelete(sessionID + "|" + taskID)
	return ok
}

// noteFileRead records "sessionID|basename" when the running turn successfully
// read a file. Which of those count as a finished task's artifact is decided at
// wake time (wakeDropDecision), because only the wake entry carries the task's
// declared list.
//
// Cleared when the session's next turn claims the slot, exactly like
// consumedTasks: a read is evidence about the turn that did it, and a later
// turn reading a different file must not inherit it.
func (h *ChatHandler) noteFileRead(sessionID, basename string) {
	if h == nil || sessionID == "" || basename == "" {
		return
	}
	h.readFiles.Store(sessionID+"|"+basename, struct{}{})
}

// readDeclared returns the subset of declared whose base name this turn read.
// Non-destructive: one turn can queue several wakes, and each of them is
// entitled to the same evidence. Growth is bounded by the turn (cleared at
// claim), not by the number of wakes.
func (h *ChatHandler) readDeclared(sessionID string, declared []string) []string {
	if h == nil || sessionID == "" || len(declared) == 0 {
		return nil
	}
	var hits []string
	for _, d := range declared {
		base := filepath.Base(d)
		if base == "" || base == "." || base == "/" {
			continue
		}
		if _, ok := h.readFiles.Load(sessionID + "|" + base); ok {
			hits = append(hits, base)
		}
	}
	return hits
}

// clearReadFiles drops a session's read evidence. Mirrors clearConsumedTasks and
// is called from the same two places.
func (h *ChatHandler) clearReadFiles(sessionID string) {
	if h == nil || sessionID == "" {
		return
	}
	prefix := sessionID + "|"
	h.readFiles.Range(func(k, _ any) bool {
		if s, ok := k.(string); ok && strings.HasPrefix(s, prefix) {
			h.readFiles.Delete(k)
		}
		return true
	})
}

// clearConsumedTasks drops any leftover markers for a session. Called when a
// turn claims the slot: markers describe "the turn that just ended", so they
// must not survive into the next one.
//
// The key separator is "|", so a session id that is a prefix of another cannot
// match — session ids never contain it.
func (h *ChatHandler) clearConsumedTasks(sessionID string) {
	if h == nil || sessionID == "" {
		return
	}
	prefix := sessionID + "|"
	h.consumedTasks.Range(func(k, _ any) bool {
		if s, ok := k.(string); ok && strings.HasPrefix(s, prefix) {
			h.consumedTasks.Delete(k)
		}
		return true
	})
}

// wakeMain delivers one actionable state to the session's agent.
//
// It starts a follow-up turn, which is the only mechanism that puts text in
// front of the model when nobody is driving the session. Two floors apply
// before that: the dedupe key (the same decision must not be announced twice)
// and the per-task budget (see wakeMaxPerTask / wakeMinInterval).
//
// When the session is busy (a turn is in flight), the wake is queued in
// pendingWake instead of being dropped. finishTurn delivers it after the
// current turn ends — the model sees the decision without waiting for the
// next user message. Wakes are delivered oldest-first and none are discarded:
// the single-slot "newest replaces the first" rule it used to have also applied
// to finished-task results, where discarding the older entry loses a
// deliverable outright.
//
// Returns true when a turn was started or the wake was queued for delivery.
func (h *ChatHandler) wakeMain(sessionID, taskID, reason, text, dedupeKey string) bool {
	if h == nil || h.Harness == nil || sessionID == "" || taskID == "" || text == "" {
		logWakeReject(sessionID, taskID, "invalid")
		return false
	}
	dedupe := ""
	if dedupeKey != "" {
		dedupe = sessionID + "|" + taskID + "|" + dedupeKey
		if _, dup := h.wakeSeen.LoadOrStore(dedupe, struct{}{}); dup {
			logWakeReject(sessionID, taskID, "dedupe")
			return false
		}
	}
	if ok, rejectReason := h.reserveWake(taskID); !ok {
		if dedupe != "" {
			h.wakeSeen.Delete(dedupe)
		}
		logWakeReject(sessionID, taskID, rejectReason)
		return false
	}
	switch h.startFollowUpTurnWithTrigger(sessionID, taskID, "wake:"+reason, text, "") {
	case followUpStarted:
		return true
	case followUpBusy:
		// Session is busy — queue the wake for finishTurn to deliver after
		// the current turn ends. The reservation is released because the
		// budget should not count against a later attempt; the queued wake
		// re-reserves when finishTurn delivers it.
		h.releaseWake(taskID)
		return h.enqueueWake(sessionID, pendingWakeEntry{
			taskID:   taskID,
			reason:   "wake:" + reason,
			text:     text,
			budgeted: true,
		})
	default:
		// A dead cause (duplicate / depth cap): queueing it would retry a wake
		// that can never start, but the budget it reserved is not spent.
		h.releaseWake(taskID)
		logWakeReject(sessionID, taskID, "followup_suppressed")
		return false
	}
}

func (h *ChatHandler) wakeStateFor(taskID string) *wakeState {
	if v, ok := h.wakeStates.Load(taskID); ok {
		if st, ok := v.(*wakeState); ok {
			return st
		}
	}
	st := &wakeState{}
	actual, _ := h.wakeStates.LoadOrStore(taskID, st)
	if cur, ok := actual.(*wakeState); ok {
		return cur
	}
	return st
}

func (h *ChatHandler) reserveWake(taskID string) (bool, string) {
	st := h.wakeStateFor(taskID)
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.total >= wakeMaxPerTask {
		return false, "task_cap"
	}
	if !st.last.IsZero() && time.Since(st.last) < wakeMinInterval {
		return false, "min_interval"
	}
	st.last = time.Now()
	st.total++
	h.persistWakeStateLocked(taskID, st)
	return true, ""
}

func (h *ChatHandler) releaseWake(taskID string) {
	st := h.wakeStateFor(taskID)
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.total > 0 {
		st.total--
	}
	st.last = time.Time{}
	h.persistWakeStateLocked(taskID, st)
}

// cleanupTaskChatState removes all chat-handler bookkeeping entries keyed by
// taskID. Called when a task reaches a terminal state (completed/failed) so
// the dedup/wake-state maps don't grow unbounded across the process lifetime.
//
// audit H2/H3/H4 (2026-11-05): followUpSeen, wakeSeen, and wakeStates had
// Store/LoadOrStore but no Delete anywhere — every follow-up and wake event
// created a permanent entry, leaking memory on a long-running server. This
// reclaims them at the natural eviction point (task terminal). progressLast
// is already cleaned at the call site.
func (h *ChatHandler) cleanupTaskChatState(taskID string) {
	if taskID == "" {
		return
	}
	h.wakeStates.Delete(taskID)
	if h.WakeStore != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := h.WakeStore.DeleteWakeState(ctx, taskID); err != nil {
			fmt.Fprintf(os.Stderr, "[chat-wake] task=%s event=persist_error op=delete_state err=%v\n", taskID, err)
		}
	}
	needle := "|" + taskID + "|"
	h.wakeSeen.Range(func(k, _ any) bool {
		if strings.Contains(k.(string), needle) {
			h.wakeSeen.Delete(k)
		}
		return true
	})
	// followUpSeen is deliberately NOT reclaimed here (D7).
	//
	// notifyTaskTerminal claims the (session, task, reason) slot and then calls
	// this function at its end, so deleting the entry here removed the record
	// the same call had just written: a redelivered terminal event found an
	// empty dedupe table and started another follow-up turn. Measured in a real
	// run: nine "engine started a turn (task_done)" lines for one task and no
	// result for eight minutes; pinned by
	// TestFollowUpTurn_SecondTerminalEventStartsNoSecondTurn.
	//
	// The entry is per (session, task, reason) and is reclaimed by
	// cleanupSessionChatState when the session is cleared, which is the only
	// event after which "this task was already answered" stops being true.
}

// cleanupSessionChatState removes all chat-handler bookkeeping entries scoped
// to sessionID. Called when a session is cleared (/clear) so per-session dedup
// maps don't retain entries for evicted sessions. audit H2/H3/H4.
func (h *ChatHandler) cleanupSessionChatState(sessionID string) {
	if sessionID == "" {
		return
	}
	prefix := sessionID + "|"
	h.followUpSeen.Range(func(k, _ any) bool {
		if strings.HasPrefix(k.(string), prefix) {
			h.followUpSeen.Delete(k)
		}
		return true
	})
	h.wakeSeen.Range(func(k, _ any) bool {
		if strings.HasPrefix(k.(string), prefix) {
			h.wakeSeen.Delete(k)
		}
		return true
	})
	// A cleared session must not inherit the previous conversation's hand-offs:
	// the poll lever would otherwise keep locking checks for tasks the user has
	// already walked away from.
	h.forgetDelegatedTasks(sessionID)
	// Same reason as the hand-off ledger above: a cleared conversation starts
	// with a fresh budget, so the request count it spent before must not follow
	// it into the next one.
	h.forgetSessionRunRequests(sessionID)
	h.forgetSessionLedger(sessionID)
	h.forgetSessionHarness(sessionID)
	// The segment manager's working set belongs to the conversation that produced
	// it: a cleared session must not keep accreting into the topic segment it was
	// in the middle of. Sealed segments are history and stay (bounded by
	// SegmentManager.MaxSealed), because dropping one would renumber every index
	// after it.
	if h.Harness != nil && h.Harness.Segments != nil {
		h.Harness.Segments.Forget("chat_" + sessionID)
	}
	h.lastSubmitterAdmin.Delete(sessionID)
	h.lastSubmitterOwner.Delete(sessionID)
	// The follow-up depth counter belongs to the conversation that spent it, and
	// it is spent for good otherwise: nothing else resets it (CleanupSession
	// deletes it but has no callers outside tests). Without this line a session
	// that has been woken three times is permanently un-wakeable, and /clear
	// makes it worse rather than better — it drops followUpSeen, so every later
	// cause looks new and is then suppressed at the depth cap with only a stderr
	// line. Measured shape: 12/12 wake-arm runs received exactly one wake, so a
	// single long conversation reaches the cap in normal use.
	h.followUpDepth.Delete(sessionID)
}

// deliverPendingWake starts a follow-up turn for the oldest wake that was
// deferred while the session was busy. Called by finishTurn after the current
// turn ends.
//
// At most one turn is started per call: the chain continues by itself, because
// that turn's finishTurn drains the next entry. Entries that cannot start a turn
// are consumed rather than retried forever:
//
//   - the turn that just ended already showed the model this task's terminal
//     state (consumed marker) — the cause was delivered, a second answer would
//     be a duplicate;
//   - a budgeted wake whose per-task budget is spent, or a cause that is a
//     duplicate of one already delivered, or a session past the depth cap.
//     A finished task's result is not budgeted: the budget exists to stop a
//     blocked task from streaming notices, not to discard deliverables.
//
// The queue object stays in the map for the session's lifetime, even when empty.
// Deleting it when it drains looks tidier and is wrong: "check empty, then
// CompareAndDelete" races an enqueue that lands in between, and the delete takes
// the just-queued entry with it — the same silent loss, now in a rarer window. A
// wakeQueue is a mutex and a nil slice, so keeping one per session costs nothing
// next to the chat session it belongs to.
func (h *ChatHandler) deliverPendingWake(sessionID string) {
	if h == nil || sessionID == "" {
		return
	}
	v, ok := h.pendingWake.Load(sessionID)
	if !ok {
		return
	}
	q, ok := v.(*wakeQueue)
	if !ok || q == nil {
		return
	}

	for {
		entry, ok := q.popFront()
		if !ok {
			return
		}
		// The turn that just ended already saw this result. Delivering it
		// again would produce a second answer and a second turn for work that
		// was finished — the defect the old "claim fails ⇒ drop" rule was
		// written to avoid, now applied only when it is actually true.
		//
		// The message says "terminal state", not "result", because that is the
		// whole of what the marker knows: noteTaskConsumed is written by
		// OnTerminalTaskSeen when the model polls task_status and sees a
		// terminal state. It never observes which files were read. Measured on
		// 041 (2026-11-18): of 58 runs dropped this way that did produce an
		// answer, 41 (71%) do not contain the artifact's own total — so the
		// claim "already read the result" was false most of the time it was
		// logged, and a log that asserts a false fact is how the next reader
		// sizes the wrong fix (FINDINGS §1.9.3, §3.11).
		if h.takeTaskConsumed(sessionID, entry.taskID) {
			mode := wakeContentSuppressSetting()
			if drop, why := h.wakeDropDecision(sessionID, entry, mode); drop {
				h.followUpSeen.Store(sessionID+"|"+entry.taskID+"|"+entry.reason, struct{}{})
				label := "suppressed"
				if mode == wakeContentSuppressOff || mode == wakeContentSuppressObserve {
					// Keep the historical wording: archived logs and every
					// census of this rule grep for "wake dropped".
					label = "wake dropped"
				}
				fmt.Fprintf(os.Stderr, "[chat-wake] session=%s task=%s event=reject reject_reason=content_suppressed %s: %s\n",
					sessionID, entry.taskID, label, why)
				continue
			}
			if mode == wakeContentSuppressRead {
				fmt.Fprintf(os.Stderr, "[chat-wake] session=%s task=%s not suppressed: "+
					"no declared artifact was read this turn; delivering wake\n", sessionID, entry.taskID)
			} else {
				fmt.Fprintf(os.Stderr, "[chat-wake] session=%s task=%s not suppressed: "+
					"answer carries 0/%d headline figures; delivering wake\n", sessionID, entry.taskID, len(entry.figures))
			}
		}
		if entry.budgeted {
			if ok, rejectReason := h.reserveWake(entry.taskID); !ok {
				logWakeReject(sessionID, entry.taskID, rejectReason)
				continue // budget spent — the event is still in the session queue
			}
		}
		switch h.startFollowUpTurnWithTriggerSeed(sessionID, entry.taskID, entry.reason, entry.text,
			wakeSeed{digest: entry.digest, fallback: entry.fallback, declared: entry.declared, figures: entry.figures, contracts: entry.contracts, source: "queue"}) {
		case followUpStarted:
			h.persistWakeDelivered(sessionID, entry.taskID, entry.reason)
			return
		case followUpBusy:
			// Another turn claimed the slot between finishTurn freeing it and
			// this call (a user message, or a concurrent follow-up). Put the
			// entry back at the head: it must keep its place, not be dropped.
			q.pushFront(entry)
			if entry.budgeted {
				h.releaseWake(entry.taskID)
			}
			return
		default:
			if entry.budgeted {
				h.releaseWake(entry.taskID)
			}
			logWakeReject(sessionID, entry.taskID, "followup_suppressed")
		}
	}
}

// ── small helpers (kept local so the payload rendering stays pure) ──────────

func str(v any) string {
	s, _ := v.(string)
	return s
}

func firstNonEmpty(vs ...string) string {
	for _, v := range vs {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func stringSlice(v any) []string {
	switch x := v.(type) {
	case []string:
		return x
	case []any:
		out := make([]string, 0, len(x))
		for _, e := range x {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}
