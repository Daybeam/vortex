package chat

import (
	"regexp"
	"strings"
)

const maxSentenceRunes = 200

// SpeechMode manages automatic sentence splitting and markdown stripping
// for voice mode (design §2.1(b)). When enabled, delta text is buffered,
// stripped of non-speakable content, split into sentences, and each
// complete sentence is emitted as an EvSpeech event.
type SpeechMode struct {
	enabled bool
	buf     strings.Builder
}

func NewSpeechMode(enabled bool) *SpeechMode {
	return &SpeechMode{enabled: enabled}
}

func (sm *SpeechMode) Enabled() bool { return sm.enabled }

// ProcessDelta processes a delta chunk and returns complete sentences
// ready to be spoken. Incomplete text is buffered until a sentence
// boundary is reached.
func (sm *SpeechMode) ProcessDelta(content string) []string {
	if !sm.enabled || content == "" {
		return nil
	}
	sm.buf.WriteString(content)
	return sm.extractSentences(false)
}

// Flush returns any remaining buffered text as a final sentence.
// Called when the delta stream ends.
func (sm *SpeechMode) Flush() []string {
	if !sm.enabled || sm.buf.Len() == 0 {
		return nil
	}
	return sm.extractSentences(true)
}

func (sm *SpeechMode) extractSentences(final bool) []string {
	raw := sm.buf.String()

	safeText, holdFrom := partitionOnUnclosedCodeBlock(raw)
	clean := stripMarkdown(safeText)
	sentences, remainder := splitSentences(clean, final)

	sm.buf.Reset()
	if holdFrom >= 0 {
		sm.buf.WriteString(raw[holdFrom:])
	}
	if remainder != "" {
		sm.buf.WriteString(remainder)
	}

	return sentences
}

// partitionOnUnclosedCodeBlock splits raw into (safeText, holdFromIndex).
// If there's an unclosed code block (odd number of ``` markers),
// everything from the last ``` onwards is held back.
// holdFromIndex is -1 when all text is safe to process.
func partitionOnUnclosedCodeBlock(raw string) (string, int) {
	fenceCount := strings.Count(raw, "```")
	if fenceCount%2 == 0 {
		return raw, -1
	}
	lastFence := strings.LastIndex(raw, "```")
	return raw[:lastFence], lastFence
}

var (
	reCodeBlock  = regexp.MustCompile("(?s)```[^\n]*\n.*?```")
	reInlineCode = regexp.MustCompile("`[^`]+`")
	reBold       = regexp.MustCompile(`\*\*([^*]+)\*\*`)
	reItalic     = regexp.MustCompile(`\*([^*]+)\*`)
	reHeading    = regexp.MustCompile(`(?m)^#{1,6}\s+`)
	reListItem   = regexp.MustCompile(`(?m)^[-*+]\s+`)
	reBlockQuote = regexp.MustCompile(`(?m)^>\s*`)
	reURL        = regexp.MustCompile(`https?://\S+`)
	reToolResult = regexp.MustCompile(`\[tool\s+\S+\s+result\]`)
	reLink       = regexp.MustCompile(`\[([^\]]+)\]\([^)]+\)`)
)

// stripMarkdown removes markdown formatting that should not be spoken aloud.
// Code blocks, inline code, URLs, and tool-result markers are removed
// entirely. Bold/italic markers, headings, list markers, and block quotes
// are stripped while keeping their text content. Links keep their label
// text but drop the URL.
func stripMarkdown(s string) string {
	s = reCodeBlock.ReplaceAllString(s, "")
	s = reInlineCode.ReplaceAllString(s, "")
	s = reLink.ReplaceAllString(s, "$1")
	s = reBold.ReplaceAllString(s, "$1")
	s = reItalic.ReplaceAllString(s, "$1")
	s = reHeading.ReplaceAllString(s, "")
	s = reListItem.ReplaceAllString(s, "")
	s = reBlockQuote.ReplaceAllString(s, "")
	s = reURL.ReplaceAllString(s, "")
	s = reToolResult.ReplaceAllString(s, "")
	return s
}

// splitSentences splits text into sentences at punctuation boundaries.
// Chinese sentence-ending punctuation (。！？；) and English equivalents
// (.!?;) are recognized. If a sentence exceeds maxSentenceRunes, it is
// force-split at the nearest comma or space. Returns (sentences, remainder).
// When final is true, the remainder is included as the last sentence.
func splitSentences(text string, final bool) ([]string, string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, ""
	}

	runes := []rune(text)
	var sentences []string
	start := 0

	for i := start; i < len(runes); i++ {
		if isSentenceEnd(runes[i]) {
			s := strings.TrimSpace(string(runes[start : i+1]))
			if s != "" {
				sentences = append(sentences, s)
			}
			start = i + 1
			continue
		}
		if i-start >= maxSentenceRunes {
			splitAt := i + 1
			for j := i; j > start && j > i-20; j-- {
				if runes[j] == '，' || runes[j] == ',' || runes[j] == ' ' {
					splitAt = j + 1
					break
				}
			}
			s := strings.TrimSpace(string(runes[start:splitAt]))
			if s != "" {
				sentences = append(sentences, s)
			}
			start = splitAt
		}
	}

	remainder := strings.TrimSpace(string(runes[start:]))
	if final && remainder != "" {
		sentences = append(sentences, remainder)
		remainder = ""
	}

	return sentences, remainder
}

func isSentenceEnd(r rune) bool {
	switch r {
	case '。', '！', '？', '；', '.', '!', '?', ';':
		return true
	}
	return false
}
