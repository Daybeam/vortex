package chat

import (
	"log"
	"strings"
	"sync"
	"unicode"

	"github.com/daybeam/vortex/core/obs"
)

// Chat repetition → curation candidates (CHAT_LONG_CONTEXT_SEGMENTS_AND_FIDELITY P5).
//
// The idea is borrowed from the TWO_TIER_KEY work: key a repeated observation at a
// fine layer (here: the normalised shape of the user's question, not the exact text)
// and let repetition itself be the signal. Three turns asking the same shape of
// question is a candidate pattern, and the engine can see it for free from indexTurn.
//
// Observation only — deliberately: a candidate is published as an event and logged,
// never turned into a skill automatically. Curated skills already have a human gate
// (GeneratedSkill.IsVerified, consumed by SkillQuickPath); inventing them from
// repetition would bypass it.

const (
	// EventChatPatternCandidate is the obs event published once per (session, key)
	// when a normalised query pattern reaches PatternCandidateThreshold.
	EventChatPatternCandidate = "chat_pattern_candidate"
	// PatternCandidateThreshold is how many same-shape turns make a candidate.
	PatternCandidateThreshold = 3
)

// patternStopwords are dropped from the normalised key so the same question asked
// with different filler words lands on the same key. Kept small and obvious: a
// stopword that carries meaning (e.g. "use", "delete") is not in the list.
var patternStopwords = map[string]bool{
	"the": true, "a": true, "an": true, "to": true, "of": true, "in": true,
	"on": true, "for": true, "and": true, "or": true, "is": true, "are": true,
	"was": true, "were": true, "be": true, "been": true, "with": true, "how": true,
	"do": true, "does": true, "did": true, "i": true, "you": true, "it": true,
	"this": true, "that": true, "these": true, "those": true, "can": true,
	"could": true, "would": true, "should": true, "please": true, "me": true,
	"my": true, "we": true, "our": true, "what": true, "why": true, "when": true,
	"where": true, "which": true, "who": true, "about": true, "from": true,
	"by": true, "at": true, "as": true, "if": true, "then": true, "than": true,
	"so": true, "not": true, "will": true, "just": true, "very": true, "some": true,
	"any": true, "all": true, "help": true, "want": true, "need": true,
}

// NormalizePatternKey reduces a user query to a repetition key.
//
//   - lower-cased;
//   - split into alphanumeric runs (a run is a contiguous stretch of letters/digits,
//     so a CJK sentence becomes one token — CJK segmentation is out of scope);
//   - all-digit tokens become "#" (templating: "service 3" and "service 7" match);
//   - stopwords and one-character ASCII tokens are dropped;
//   - tokens are joined by single spaces, order preserved.
//
// Returns "" when the result is too short to be a meaningful key (under 4 runes) —
// callers treat that as "not a candidate" rather than counting noise.
func NormalizePatternKey(query string) string {
	lower := strings.ToLower(query)
	tokens := make([]string, 0, 8)
	start := -1
	flush := func(end int) {
		if start < 0 {
			return
		}
		tok := lower[start:end]
		start = -1
		allDigits := true
		for _, r := range tok {
			if !unicode.IsDigit(r) {
				allDigits = false
				break
			}
		}
		if allDigits {
			tok = "#"
		}
		if patternStopwords[tok] {
			return
		}
		if len([]rune(tok)) < 2 {
			return
		}
		tokens = append(tokens, tok)
	}
	for i, r := range lower {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			if start < 0 {
				start = i
			}
			continue
		}
		flush(i)
	}
	flush(len(lower))
	key := strings.Join(tokens, " ")
	if len([]rune(key)) < 4 {
		return ""
	}
	return key
}

// PatternCandidateTracker counts normalised query keys per session and reports the
// first time one reaches the threshold. Safe for concurrent use; shared across the
// per-request harness clones (the state is a property of the conversation, not the
// request — hence the sessionID in the key).
type PatternCandidateTracker struct {
	mu      sync.Mutex
	counts  map[string]int
	emitted map[string]bool
}

// NewPatternCandidateTracker returns an empty tracker.
func NewPatternCandidateTracker() *PatternCandidateTracker {
	return &PatternCandidateTracker{}
}

// Observe records one query for a session. It returns the normalised key, the new
// count, and emit=true exactly once — on the occurrence that crosses the threshold.
// A nil tracker or an unkeyable query is a no-op.
func (t *PatternCandidateTracker) Observe(sessionID, query string) (key string, count int, emit bool) {
	if t == nil {
		return "", 0, false
	}
	key = NormalizePatternKey(query)
	if key == "" {
		return "", 0, false
	}
	k := sessionID + "|" + key
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.counts == nil {
		t.counts = make(map[string]int)
	}
	if t.emitted == nil {
		t.emitted = make(map[string]bool)
	}
	t.counts[k]++
	n := t.counts[k]
	if n >= PatternCandidateThreshold && !t.emitted[k] {
		t.emitted[k] = true
		return key, n, true
	}
	return key, n, false
}

// observePatternCandidate hooks indexTurn into the tracker. On the once-per-key
// crossing it logs and publishes EventChatPatternCandidate. Never creates a skill.
func (h *ChatHarness) observePatternCandidate(sessionID, query string) {
	if h == nil {
		return
	}
	key, n, emit := h.PatternCandidates.Observe(sessionID, query)
	if !emit {
		return
	}
	scope := chatArchiveTaskID(sessionID)
	log.Printf("[chat] pattern candidate session=%s key=%q count=%d (observation only; no skill created)",
		sessionID, key, n)
	obs.DefaultBus.Publish(obs.NewAgentEvent(scope, "", EventChatPatternCandidate, map[string]any{
		"pattern_key": key,
		"count":       n,
		"threshold":   PatternCandidateThreshold,
	}))
}
