package gateway

import (
	"context"
	"fmt"
	"log"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/daybeam/vortex/pkg/redactpatterns"
)

// tokenPattern matches complete [REDACTED_N] tokens (P3: unmatched detection).
var tokenPattern = regexp.MustCompile(`\[REDACTED_\d+\]`)

// secretRegexes are the shared credential/PII shapes.
//
// S5 (2026-12-22): this list used to be a copy of core/redact's, and the two had
// drifted — this one knew about Google `AIza…` keys and the other did not, while
// both matched `sk-[a-zA-Z0-9]{20,}`, which misses every `sk-proj-…` / `sk-ant-…`
// key because of the hyphens. One list now, in pkg/redactpatterns.
var secretRegexes = sharedSecretRegexes()

func sharedSecretRegexes() []*regexp.Regexp {
	shared := redactpatterns.All()
	out := make([]*regexp.Regexp, 0, len(shared))
	for _, p := range shared {
		out = append(out, p.Re)
	}
	return out
}

// sessionVault holds the bidirectional token mapping for one task session.
type sessionVault struct {
	tokenToValue map[string]string // "[REDACTED_1]" → "sk-abc..."
	valueToToken map[string]string // "sk-abc..."    → "[REDACTED_1]"
	counter      int
}

// SanitizerProxy implements bidirectional PII tokenization (design §3.1).
// Outbound prompts get secrets replaced with deterministic tokens; inbound
// tool calls get tokens restored to real values before local execution.
// Each TaskID gets an isolated, ephemeral vault that auto-expires on Clear.
type SanitizerProxy struct {
	mu     sync.RWMutex
	vaults map[string]*sessionVault // taskID → vault
}

// NewSanitizerProxy creates a ready-to-use SanitizerProxy.
func NewSanitizerProxy() *SanitizerProxy {
	return &SanitizerProxy{
		vaults: make(map[string]*sessionVault),
	}
}

// Mask replaces sensitive patterns in input with deterministic session tokens
// (e.g. "sk-abc123..." → "[REDACTED_1]"). The same secret within the same
// session always maps to the same token, enabling the external LLM to reason
// about entities consistently. The mapping is stored in the session vault.
//
// Shape-based only. Semantic judgement (a name, a customer number) needs context,
// which is what MaskContext is for; this entry point keeps the context.Background()
// behaviour for callers that genuinely have none.
func (s *SanitizerProxy) Mask(input string, taskID string) string {
	return s.MaskContext(context.Background(), input, taskID)
}

// MaskContext is Mask plus the optional semantic judge.
//
// Judge spans are applied FIRST (right to left, so offsets stay valid), then the
// regex pass runs over the result. That order matters twice: the judge sees the
// original text (it can use surrounding context), and the regex pass can never
// re-match a token the judge just inserted.
//
// The judge call happens OUTSIDE the vault lock — it may be a model call, and
// holding the lock across it would serialise every task behind the slowest one.
//
// 2026-12-23: the spans now come from the background learner rather than from a
// live judge call. Measured 1.0-2.6s per sentence against this path's 120ms
// budget, so an inline judge always timed out and protected nothing. Unseen
// candidates are scheduled instead and covered from the next turn on — see
// pii_judge_async.go for the trade-off, stated plainly.
func (s *SanitizerProxy) MaskContext(ctx context.Context, input string, taskID string) string {
	if spans := learnedJudgeSpans(taskID, input); len(spans) > 0 {
		s.mu.Lock()
		vault := s.vaultLocked(taskID)
		for i := len(spans) - 1; i >= 0; i-- {
			sp := spans[i]
			value := input[sp.Start:sp.End]
			input = input[:sp.Start] + vault.token(value) + input[sp.End:]
		}
		s.mu.Unlock()
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	vault := s.vaultLocked(taskID)

	for _, re := range secretRegexes {
		input = re.ReplaceAllStringFunc(input, vault.token)
	}
	return input
}

// vaultLocked returns the task's vault, creating it on first use. Caller holds
// s.mu.
func (s *SanitizerProxy) vaultLocked(taskID string) *sessionVault {
	if vault, ok := s.vaults[taskID]; ok {
		return vault
	}
	vault := &sessionVault{
		tokenToValue: make(map[string]string),
		valueToToken: make(map[string]string),
	}
	s.vaults[taskID] = vault
	return vault
}

// token returns the session-stable token for value, allocating one on first sight.
func (v *sessionVault) token(value string) string {
	if token, exists := v.valueToToken[value]; exists {
		return token
	}
	v.counter++
	token := fmt.Sprintf("[REDACTED_%d]", v.counter)
	v.tokenToValue[token] = value
	v.valueToToken[value] = token
	return token
}

// Unmask restores real values for tokens in the given input, using the
// session vault. If the taskID has no vault or a token is not found,
// the token is left unchanged (fail-safe: no data fabrication).
func (s *SanitizerProxy) Unmask(maskedInput string, taskID string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()

	vault, ok := s.vaults[taskID]
	if !ok {
		if tokenPattern.MatchString(maskedInput) {
			log.Printf("WARN: SanitizerProxy.Unmask: no vault for taskID %q but input contains %d token(s); vault may have been cleared prematurely", taskID, len(tokenPattern.FindAllString(maskedInput, -1)))
		}
		return maskedInput
	}

	result := maskedInput
	for token, value := range vault.tokenToValue {
		result = strings.ReplaceAll(result, token, value)
	}

	if remaining := tokenPattern.FindAllString(result, -1); len(remaining) > 0 {
		log.Printf("WARN: SanitizerProxy.Unmask: %d unmatched token(s) remain after unmask for taskID %q: %v", len(remaining), taskID, remaining)
	}
	return result
}

// Clear removes the session vault for the given taskID. Call this on task
// completion to prevent unbounded memory growth and enforce ephemeral scope.
//
// Also clears what the background judge learned about this task: that map is an
// index into exactly the strings this vault held, so leaving it behind would
// outlive the lifetime this method exists to enforce (pii_judge_async.go).
func (s *SanitizerProxy) Clear(taskID string) {
	s.mu.Lock()
	delete(s.vaults, taskID)
	s.mu.Unlock()
	// Outside s.mu: the learner takes its own lock, and there is no reason to hold
	// two of them in a nested order just to delete a map entry.
	ForgetLearnedTask(taskID)
}

// Remask is Unmask's inverse, for the persistence boundary.
//
// Rationale (B1 option (c), 2026-12-23): restoration is what lets a task keep
// working — a tool gets the real password and the run succeeds. The harm was never
// the live value, it was the value LANDING ON DISK: the trace, the experience
// store, an event stream. Those are read later, by other tasks and other sessions,
// which is the only leak that survives the process.
//
// So the rule is "usable in memory, never written in the clear": whatever is about
// to be persisted is passed through here first, and every restored value goes back
// to the token it came from. A caller that has no vault (sanitization off) gets the
// text unchanged.
//
// Longest value first: replacing a shorter value that happens to be a substring of
// a longer one would corrupt the longer match and leave half a secret behind
// ("sk-abc" matched inside "sk-abcdef" leaves "[REDACTED_1]def").
func (s *SanitizerProxy) Remask(text string, taskID string) string {
	if text == "" {
		return text
	}
	s.mu.RLock()
	vault, ok := s.vaults[taskID]
	if !ok || len(vault.tokenToValue) == 0 {
		s.mu.RUnlock()
		return text
	}
	// Copy under the lock; the replacement below can be long and must not hold up
	// other tasks' masking.
	values := make([]string, 0, len(vault.tokenToValue))
	for _, value := range vault.tokenToValue {
		if value != "" {
			values = append(values, value)
		}
	}
	valueToToken := make(map[string]string, len(vault.tokenToValue))
	for token, value := range vault.tokenToValue {
		valueToToken[value] = token
	}
	s.mu.RUnlock()

	if len(values) == 0 {
		return text
	}
	sort.Slice(values, func(i, j int) bool { return len(values[i]) > len(values[j]) })
	for _, value := range values {
		text = strings.ReplaceAll(text, value, valueToToken[value])
	}
	return text
}

// RemaskAny applies Remask across every live vault.
//
// For the one caller that has no task id at hand — the experience store, whose
// records are keyed by task family rather than by the run that produced them. It
// is deliberately the fallback and not the default: scanning every vault is O(tasks)
// per string, so a site that knows its taskID must use Remask instead.
func (s *SanitizerProxy) RemaskAny(text string) string {
	if text == "" {
		return text
	}
	s.mu.RLock()
	taskIDs := make([]string, 0, len(s.vaults))
	for id := range s.vaults {
		taskIDs = append(taskIDs, id)
	}
	s.mu.RUnlock()
	for _, id := range taskIDs {
		text = s.Remask(text, id)
	}
	return text
}
