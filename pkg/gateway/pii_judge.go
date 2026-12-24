package gateway

import (
	"context"
	"sort"
	"sync/atomic"
	"time"
)

// Span is a byte range of the ORIGINAL text that must be tokenized.
type Span struct {
	Start int
	End   int
	// Label is for diagnostics/telemetry only ("person_name", "address", …). It
	// never reaches the provider: the replacement is the same [REDACTED_N] token
	// the regex path produces, so a judge cannot leak its reasoning through the
	// prompt by accident.
	Label string
}

// PIIJudge decides whether text contains personal data the regex table does not
// know about.
//
// WHY THIS EXISTS (2026-12-22): pkg/redactpatterns catches things with a SHAPE —
// keys, tokens, emails, phone numbers. It cannot catch a name, a street address in
// prose, a customer number, or an internal project code: those are only sensitive
// because of what they are, which is a semantic question. The hook below is where
// a local classifier (System One and friends) answers that question, with the
// regex table kept as the fast, deterministic floor.
//
// DESIGN CONSTRAINTS a judge implementation must respect:
//
//   - Return SPANS, not rewritten text. The caller owns tokenization, so the same
//     value always maps to the same token within a session (the model can then
//     reason about "the same entity" across turns) and the vault stays the single
//     source for restoration.
//   - An error means "no opinion", never "everything is sensitive". A judge that
//     fails must degrade to regex-only behaviour, not block the request or blank
//     the prompt.
//   - It runs on the outbound path, before the provider call, so it has a latency
//     budget measured in milliseconds. Cache by value hash; do not call per turn
//     for the same text.
//   - It must be safe to call concurrently from several tasks.
type PIIJudge interface {
	SensitiveSpans(ctx context.Context, text string) ([]Span, error)
}

// piiJudge is nil by default: regex-only, byte-identical to the pre-hook
// behaviour. SetPIIJudge(nil) restores that.
var piiJudge atomic.Pointer[PIIJudge]

// judgeAsync is the background learner that uses the installed judge.
//
// It exists because the judge cannot meet the outbound budget: measured 1.0-2.6s
// per sentence against 120ms, on a real laya-multilingual (2026-12-23). Running it
// inline therefore always timed out, wasted a model call, and left the prompt
// exactly as protected as the regex table alone. See pii_judge_async.go.
var judgeAsync atomic.Pointer[judgeLearner]

// SetPIIJudge installs (or clears, with nil) the semantic judge.
//
// Installing one also starts the background learner; clearing it stops the
// learner and drops what it had learned, so turning the feature off really turns
// it off instead of leaving stale verdicts to keep masking.
func SetPIIJudge(j PIIJudge) {
	old := judgeAsync.Swap(nil)
	if old != nil {
		old.close()
	}
	if j == nil {
		piiJudge.Store(nil)
		return
	}
	piiJudge.Store(&j)
	judgeAsync.Store(newJudgeLearner(j))
}

// FlushPIIJudge waits for the background learner to drain. Test/shutdown helper:
// production code never waits for the judge.
func FlushPIIJudge(timeout time.Duration) bool {
	l := judgeAsync.Load()
	if l == nil {
		return true
	}
	return l.flush(timeout)
}

// PIIJudgeEnabled reports whether a judge is installed — used by callers that want
// to skip building judge input when there is nothing to ask.
func PIIJudgeEnabled() bool { return piiJudge.Load() != nil }

// ForgetLearnedTask drops what the background learner remembers about one task.
//
// The caller is the vault's Clear(taskID), on task completion. The vault is
// ephemeral; the verdict index built from its contents has to be too, or a
// long-lived process accumulates one bucket per task forever — and keeps the
// task's own vocabulary after the task is over.
func ForgetLearnedTask(taskID string) {
	if l := judgeAsync.Load(); l != nil {
		l.forget(taskID)
	}
}

// maxJudgeSpans bounds how much one judge call may redact. A judge that returns
// "everything" (a broken prompt, a runaway model) must not turn the prompt into a
// row of tokens: that would silently destroy the task instead of protecting it.
const maxJudgeSpans = 200

// learnedJudgeSpans is what MaskContext uses: the verdicts this task has already
// learned, plus a non-blocking schedule for anything unseen.
//
// Kept separate from judgeSpans so the two call shapes stay distinguishable in
// code review: this one must never block, that one must never be called from the
// outbound path (it waits on a model).
func learnedJudgeSpans(taskID, text string) []Span {
	l := judgeAsync.Load()
	if l == nil {
		return nil
	}
	spans := l.spans(taskID, text)
	if len(spans) > maxJudgeSpans {
		spans = spans[:maxJudgeSpans]
	}
	return spans
}

// judgeSpans asks the installed judge for spans and returns only those that are
// usable: in range, non-empty, non-overlapping, ordered, and within the cap.
// Anything a buggy or hostile judge returns is dropped rather than trusted.
//
// NOT used by the outbound path any more (see learnedJudgeSpans). Kept as the
// explicit synchronous entry point: a caller that can genuinely afford seconds —
// a batch job, an offline pass — may still ask directly.
func judgeSpans(ctx context.Context, text string) []Span {
	holder := piiJudge.Load()
	if holder == nil || text == "" {
		return nil
	}
	spans, err := (*holder).SensitiveSpans(ctx, text)
	if err != nil || len(spans) == 0 {
		// Err == "no opinion": keep the regex result. Deliberately not logged at
		// warn level — a judge that is merely unavailable would flood the log every
		// turn, and the fallback is safe by construction.
		return nil
	}

	clean := make([]Span, 0, len(spans))
	for _, sp := range spans {
		if sp.Start < 0 || sp.End > len(text) || sp.Start >= sp.End {
			continue
		}
		clean = append(clean, sp)
	}
	sort.Slice(clean, func(i, j int) bool { return clean[i].Start < clean[j].Start })

	// Drop overlaps: keeping the earlier span means the later one's offsets would
	// be wrong once the first replacement changes the length.
	out := clean[:0]
	lastEnd := -1
	for _, sp := range clean {
		if sp.Start < lastEnd {
			continue
		}
		out = append(out, sp)
		lastEnd = sp.End
		if len(out) == maxJudgeSpans {
			break
		}
	}
	return out
}
