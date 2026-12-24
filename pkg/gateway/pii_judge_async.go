package gateway

import (
	"context"
	"strings"
	"sync"
	"time"
)

// Asynchronous semantic judging.
//
// Measured 2026-12-23 against a real laya-multilingual: 1.0-2.6s per sentence, on
// an outbound path whose whole budget is 120ms. Running the judge inline therefore
// does not "sometimes" time out — it always does, and the feature silently decays
// into "regex only, with a wasted model call". So the judge no longer runs inline
// at all.
//
// What replaces it: the outbound path masks with the regex table and with whatever
// this session has ALREADY learned, and hands any unseen candidate to a background
// worker. When the worker answers, the verdict is remembered for that task, and
// every later masking pass covers it — the next turn, the next tool result, the
// next file the task sends.
//
// The cost is stated rather than hidden: the FIRST occurrence of a semantic term
// goes out unmasked (regex still applies). From the second turn on it is covered.
// That is the trade the user chose over "mask everything, guess what is personal",
// and over "block the turn for two seconds".
//
// Bounds, all of which matter because this runs on every prompt:
//   - the queue is fixed size and enqueueing never blocks (a full queue drops the
//     candidate; the regex result still protected the turn);
//   - one candidate is judged once at a time per task (dedupe by value);
//   - learned verdicts are capped per task, oldest evicted;
//   - the worker's own timeout is generous (seconds) because nothing waits on it.

const (
	judgeQueueSize    = 256
	judgeLearnTimeout = 8 * time.Second
	judgeLearnedCap   = 4096
)

type learnItem struct {
	taskID string
	text   string
}

// judgeLearner owns the background worker and the per-task verdict memory.
type judgeLearner struct {
	judge PIIJudge

	mu       sync.Mutex
	learned  map[string]map[string]bool // taskID → lower(value) → sensitive
	order    map[string][]string        // taskID → insertion order for eviction
	inflight map[string]struct{}        // taskID + "\x00" + value

	queue chan learnItem
	stop  chan struct{}
	once  sync.Once
	wg    sync.WaitGroup
}

func newJudgeLearner(j PIIJudge) *judgeLearner {
	l := &judgeLearner{
		judge:    j,
		learned:  make(map[string]map[string]bool),
		order:    make(map[string][]string),
		inflight: make(map[string]struct{}),
		queue:    make(chan learnItem, judgeQueueSize),
		stop:     make(chan struct{}),
	}
	l.wg.Add(1)
	go l.run()
	return l
}

func (l *judgeLearner) close() {
	if l == nil {
		return
	}
	l.once.Do(func() { close(l.stop) })
	// Drain what is queued, then wait only briefly for an in-flight judgement.
	//
	// Not a full wait on purpose: an in-flight call can sit for the whole
	// judgeLearnTimeout (8s), and this runs inside SetPIIJudge(nil) — a config
	// reload must not stall for seconds behind a model that may never answer. A
	// lost verdict costs one re-ask; a stalled reload costs the process.
	for {
		select {
		case <-l.queue:
		default:
			done := make(chan struct{})
			go func() { l.wg.Wait(); close(done) }()
			select {
			case <-done:
			case <-time.After(250 * time.Millisecond):
			}
			return
		}
	}
}

func (l *judgeLearner) run() {
	defer l.wg.Done()
	for {
		select {
		case <-l.stop:
			return
		case item := <-l.queue:
			l.learn(item)
		}
	}
}

// learn asks the judge about one candidate unit and records the verdict.
func (l *judgeLearner) learn(item learnItem) {
	defer func() {
		l.mu.Lock()
		delete(l.inflight, item.taskID+"\x00"+strings.ToLower(item.text))
		l.mu.Unlock()
	}()
	ctx, cancel := context.WithTimeout(context.Background(), judgeLearnTimeout)
	defer cancel()
	spans, err := l.judge.SensitiveSpans(ctx, item.text)
	if err != nil {
		// "No opinion": remember nothing, so the next turn simply asks again
		// instead of caching a wrong answer.
		return
	}
	sensitive := false
	for _, sp := range spans {
		if sp.Start == 0 && sp.End == len(item.text) {
			sensitive = true
			break
		}
	}
	l.remember(item.taskID, strings.ToLower(item.text), sensitive)
}

func (l *judgeLearner) remember(taskID, value string, sensitive bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	m := l.learned[taskID]
	if m == nil {
		m = make(map[string]bool)
		l.learned[taskID] = m
	}
	if _, exists := m[value]; !exists {
		order := l.order[taskID]
		if len(order) >= judgeLearnedCap {
			oldest := order[0]
			l.order[taskID] = order[1:]
			delete(m, oldest)
		}
		l.order[taskID] = append(l.order[taskID], value)
	}
	m[value] = sensitive
}

func (l *judgeLearner) verdict(taskID, value string) (bool, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	m := l.learned[taskID]
	if m == nil {
		return false, false
	}
	v, ok := m[value]
	return v, ok
}

// forget drops everything this task taught the learner.
//
// The vault has a lifecycle — Clear(taskID) on task completion — and this map is
// an index INTO that vault's contents: the candidate strings are substrings of the
// task's own prompts. Leaving it behind after Clear meant a long-lived process kept
// one bucket (up to judgeLearnedCap entries) per task it had ever seen, and kept
// the task's vocabulary after the task itself was gone.
//
// A judgement already in flight when this runs will write its verdict afterwards,
// re-creating one bucket for a task that no longer exists. That is bounded by the
// in-flight items (at most one per task, by the dedupe) and is the price of not
// waiting seconds for a model that may never answer — the same trade close() makes.
func (l *judgeLearner) forget(taskID string) {
	if l == nil || taskID == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.learned, taskID)
	delete(l.order, taskID)
	prefix := taskID + "\x00"
	for key := range l.inflight {
		if strings.HasPrefix(key, prefix) {
			delete(l.inflight, key)
		}
	}
}

// enqueue schedules a candidate for judging unless it is already known or already
// in flight. Never blocks: a full queue drops the candidate.
func (l *judgeLearner) enqueue(taskID, value string) {
	key := taskID + "\x00" + value
	l.mu.Lock()
	if _, busy := l.inflight[key]; busy {
		l.mu.Unlock()
		return
	}
	l.inflight[key] = struct{}{}
	l.mu.Unlock()

	select {
	case l.queue <- learnItem{taskID: taskID, text: value}:
	default:
		// Full: forget the reservation so a later turn can retry it.
		l.mu.Lock()
		delete(l.inflight, key)
		l.mu.Unlock()
	}
}

// spans masks what this task has already learned, and schedules the rest.
//
// Only learned verdicts produce spans. Nothing here waits for the judge, which is
// the entire point: the outbound request keeps its 120ms.
func (l *judgeLearner) spans(taskID, text string) []Span {
	if l == nil || text == "" {
		return nil
	}
	units := splitJudgeUnits(text, defaultJudgeMinLen)
	if len(units) == 0 {
		return nil
	}
	var out []Span
	for _, u := range units {
		key := strings.ToLower(u.text)
		sensitive, known := l.verdict(taskID, key)
		if known {
			if sensitive {
				out = append(out, Span{Start: u.start, End: u.end, Label: "judge_learned"})
			}
			continue
		}
		l.enqueue(taskID, key)
	}
	return out
}

// flush waits for the queue to drain, for tests and for shutdown paths that want
// an answer before the process goes away.
func (l *judgeLearner) flush(timeout time.Duration) bool {
	if l == nil {
		return true
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if len(l.queue) == 0 {
			// Give the in-flight item a moment to finish writing its verdict.
			time.Sleep(5 * time.Millisecond)
			if len(l.queue) == 0 {
				return true
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	return false
}
