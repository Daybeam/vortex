package gateway

import (
	"context"
	"errors"
	"hash/fnv"
	"sort"
	"strings"
	"sync"
	"time"
)

// Semantic PII judging on top of a binary yes/no classifier.
//
// The judge hook (pii_judge.go) says what a judge must look like; this is the
// implementation that turns "is this text personal data?" into spans. It is
// deliberately split from the wire: BatchJudge below is a tiny interface, so the
// System One adapter lives in providers/ and this file stays testable without a
// model.
//
// WHY CANDIDATES AND NOT A MODEL-CHOSEN RANGE: an LLM asked for byte offsets
// gets them wrong (off-by-one, overlapping, past the end), and a wrong offset
// tokenizes the wrong characters — silently, because the output still looks
// like a masked prompt. So we choose the units, ask only yes/no about each, and
// compute the spans ourselves from positions we already know. Deduplication is a
// free side effect: the same token asks one question, not N.

// BatchJudge answers yes/no sensitivity questions about short strings.
//
// One call, many items: a per-item round trip would not survive the outbound
// path's millisecond budget.
type BatchJudge interface {
	// Verdicts returns a verdict per item key. A missing key means "no opinion"
	// and is treated as not sensitive — absence must never mean "sensitive".
	Verdicts(ctx context.Context, items []JudgeItem) (map[string]bool, error)
}

// JudgeItem is one unit the judge is asked about.
type JudgeItem struct {
	// Key is what the verdict is returned under. It is a hash of Text, so a
	// repeated value costs one question and the map cannot be abused to probe
	// for other items' answers.
	Key string
	// Text is the unit itself, trimmed. Never sent anywhere but the judge.
	Text string
}

// SystemOneJudgeConfig bounds one judging pass.
type SystemOneJudgeConfig struct {
	// Timeout is the whole batch's budget. Zero means 120ms.
	Timeout time.Duration
	// MaxItems caps the questions per call. Zero means maxJudgeSpans (200) —
	// beyond that the outbound path would pay more in judge latency than the
	// prompt costs to send.
	MaxItems int
	// CacheSize bounds the value→verdict cache. Zero means 4096 entries.
	CacheSize int
	// MinLen skips units too short to be a name/address (default 3). Single
	// characters and punctuation are noise.
	MinLen int
}

const (
	defaultJudgeTimeout   = 120 * time.Millisecond
	defaultJudgeCacheSize = 4096
	defaultJudgeMinLen    = 3
)

// Errors are values, not failures of the turn: the caller treats every one of
// them as "no opinion" and keeps the regex result.
var (
	errNoJudge       = errors.New("pii judge: no classifier installed")
	errJudgeTooLarge = errors.New("pii judge: prompt has more candidate units than one batch may judge")
)

// SystemOneJudge implements PIIJudge over a BatchJudge.
type SystemOneJudge struct {
	judge BatchJudge
	cfg   SystemOneJudgeConfig

	mu    sync.Mutex
	cache map[string]bool
	order []string // insertion order, for a bounded eviction
}

// NewSystemOneJudge wraps a classifier with the span logic. A nil judge yields a
// judge that always errors — which the caller reads as "no opinion", i.e. the
// regex-only behaviour, never as "everything is sensitive".
func NewSystemOneJudge(j BatchJudge, cfg SystemOneJudgeConfig) *SystemOneJudge {
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultJudgeTimeout
	}
	if cfg.MaxItems <= 0 {
		cfg.MaxItems = maxJudgeSpans
	}
	if cfg.CacheSize <= 0 {
		cfg.CacheSize = defaultJudgeCacheSize
	}
	if cfg.MinLen <= 0 {
		cfg.MinLen = defaultJudgeMinLen
	}
	return &SystemOneJudge{judge: j, cfg: cfg, cache: make(map[string]bool)}
}

// SensitiveSpans answers the judge contract.
//
// Returns an error (never a partial verdict) when the classifier fails or the
// batch exceeds its deadline: the caller must then fall back to regex-only, and a
// half-judged prompt would silently un-mask whatever the batch did not reach.
func (j *SystemOneJudge) SensitiveSpans(ctx context.Context, text string) ([]Span, error) {
	// Empty text first: there is nothing to ask about, so this is not a failure
	// even when no classifier is installed.
	if text == "" {
		return nil, nil
	}
	if j == nil || j.judge == nil {
		return nil, errNoJudge
	}
	units := splitJudgeUnits(text, j.cfg.MinLen)
	if len(units) == 0 {
		return nil, nil
	}

	// Deduplicate by value: one question per distinct string.
	byKey := make(map[string][]Span, len(units))
	var order []string
	for _, u := range units {
		key := judgeKey(u.text)
		if _, seen := byKey[key]; !seen {
			order = append(order, key)
		}
		byKey[key] = append(byKey[key], Span{Start: u.start, End: u.end})
	}

	verdicts := make(map[string]bool, len(order))
	var ask []JudgeItem
	for _, key := range order {
		if cached, ok := j.lookup(key); ok {
			verdicts[key] = cached
			continue
		}
		ask = append(ask, JudgeItem{Key: key, Text: text[byKey[key][0].Start:byKey[key][0].End]})
	}

	if len(ask) > j.cfg.MaxItems {
		// Not an error: judging the first N and skipping the rest would leave
		// part of the prompt un-judged, which is the failure mode we refuse. The
		// prompt is simply too large to judge; say so.
		return nil, errJudgeTooLarge
	}
	if len(ask) > 0 {
		batchCtx, cancel := context.WithTimeout(ctx, j.cfg.Timeout)
		defer cancel()
		got, err := j.judge.Verdicts(batchCtx, ask)
		if err != nil {
			return nil, err
		}
		for _, item := range ask {
			sensitive := got[item.Key]
			verdicts[item.Key] = sensitive
			j.remember(item.Key, sensitive)
		}
	}

	var spans []Span
	for key, sensitive := range verdicts {
		if !sensitive {
			continue
		}
		spans = append(spans, byKey[key]...)
	}
	sort.Slice(spans, func(a, b int) bool { return spans[a].Start < spans[b].Start })
	return spans, nil
}

// judgeUnit is one candidate with the offsets it was cut from.
type judgeUnit struct {
	text  string
	start int
	end   int
}

// splitJudgeUnits cuts the text into candidate units, preserving byte offsets.
//
// Units are runs of non-space characters. That is coarse for prose ("the invoice
// belongs to Ana Duarte" yields "Ana" and "Duarte" separately) but it is exact
// and it never invents positions; the caller can judge finer later without
// changing the contract. Punctuation is trimmed from both ends so "Ana," and
// "Ana" share one question and one cache entry.
func splitJudgeUnits(text string, minLen int) []judgeUnit {
	var out []judgeUnit
	i := 0
	for i < len(text) {
		for i < len(text) && isSpaceByte(text[i]) {
			i++
		}
		start := i
		for i < len(text) && !isSpaceByte(text[i]) {
			i++
		}
		if i <= start {
			break
		}
		trimmed := strings.Trim(text[start:i], "\"'`.,;:!?()[]{}<>|/\\")
		if len(trimmed) < minLen {
			continue
		}
		off := strings.Index(text[start:i], trimmed)
		if off < 0 {
			continue
		}
		out = append(out, judgeUnit{text: trimmed, start: start + off, end: start + off + len(trimmed)})
	}
	return out
}

func isSpaceByte(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

// judgeKey is a stable, non-reversible handle for a value. Hashing rather than
// using the value itself keeps the judge's answer map from doubling as a
// plaintext index of everything the prompt contained.
func judgeKey(s string) string {
	h := fnv.New64a()
	_, _ = h.Write([]byte(s))
	var buf [8]byte
	v := h.Sum64()
	for i := 0; i < 8; i++ {
		buf[i] = byte(v >> (8 * i))
	}
	return string(buf[:])
}

func (j *SystemOneJudge) lookup(key string) (bool, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	v, ok := j.cache[key]
	return v, ok
}

// remember caches a verdict with insertion-order eviction. Not an LRU on
// purpose: a map plus a slice is enough at this size, and an LRU would need to
// touch the order on every hit, which is work on the hot outbound path.
func (j *SystemOneJudge) remember(key string, sensitive bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if _, exists := j.cache[key]; !exists {
		if len(j.order) >= j.cfg.CacheSize {
			oldest := j.order[0]
			j.order = j.order[1:]
			delete(j.cache, oldest)
		}
		j.order = append(j.order, key)
	}
	j.cache[key] = sensitive
}
