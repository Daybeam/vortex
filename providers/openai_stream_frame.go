package providers

import (
	"encoding/json"
	"log"
	"strings"
)

// OpenAI-compatible SSE frame accumulation, extracted from
// (*OpenAIProvider).StreamComplete.
//
// Why it is a type and not a loop body: StreamComplete is frozen by the size
// ratchet, and every fix this year added frames to it (the `data:`-without-space
// variant, reasoning_content, usage-only frames, and now embedded error frames
// plus sparse tool-call indices). The loop is now four lines of plumbing and the
// wire quirks live here, where they can be tested by feeding a chunk sequence
// instead of by standing up an httptest server.

// openaiStreamChunk is one SSE frame. Every field is optional depending on the
// gateway; a frame may carry content, reasoning, a tool-call fragment, usage, a
// finish_reason, an error, or several of those at once.
type openaiStreamChunk struct {
	// Error is the embedded-failure form: HTTP 200, failure inside the stream.
	//   data: {"error":{"message":"...","type":"insufficient_quota"}}
	// The frame parses cleanly and carries no choices, so without this field it
	// was dropped — after which an empty stream fell through to a SECOND,
	// non-streaming request (an extra provider call charged to the pool, with
	// the real reason discarded) and a partially-streamed answer was returned
	// as if it were complete.
	Error *struct {
		Message string          `json:"message"`
		Type    string          `json:"type"`
		Code    json.RawMessage `json:"code"`
	} `json:"error"`
	Choices []struct {
		Delta struct {
			Content          string                `json:"content"`
			ReasoningContent string                `json:"reasoning_content"`
			ToolCalls        []openaiToolCallDelta `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage struct {
		PromptTokens        int `json:"prompt_tokens"`
		CompletionTokens    int `json:"completion_tokens"`
		PromptTokensDetails struct {
			CachedTokens int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
	} `json:"usage"`
}

// openaiToolCallDelta is one frame's fragment of one tool call. Name and id
// arrive once; arguments arrive split across many frames.
type openaiToolCallDelta struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// openaiStreamAcc is the running state of one streamed completion.
type openaiStreamAcc struct {
	text         strings.Builder
	toolCalls    map[int]*streamingToolCall
	promptTokens int
	completion   int
	cached       int
	// finishReason is only sent on the frame that closes the message. Last
	// non-empty value wins: some gateways emit "" on intermediate frames.
	finishReason string
}

func newOpenAIStreamAcc() *openaiStreamAcc {
	return &openaiStreamAcc{toolCalls: make(map[int]*streamingToolCall)}
}

// apply folds one frame into the accumulator.
//
// Returns an error only for an embedded error frame; the caller returns it
// together with the text collected so far, so a mid-stream failure is visible
// as a failure rather than as a short answer.
func (a *openaiStreamAcc) apply(chunk *openaiStreamChunk, onChunk func(string) error) error {
	if chunk == nil {
		return nil
	}
	if chunk.Error != nil {
		return &ProviderError{Msg: "stream error frame: " + streamErrorText(chunk.Error.Message, chunk.Error.Type)}
	}
	// Usage is read before the choices early-return: the final frame (with
	// stream_options.include_usage=true) carries usage and no choices, so
	// skipping on empty choices would lose the token counts entirely.
	if chunk.Usage.PromptTokens > 0 || chunk.Usage.CompletionTokens > 0 {
		a.promptTokens = chunk.Usage.PromptTokens
		a.completion = chunk.Usage.CompletionTokens
		a.cached = chunk.Usage.PromptTokensDetails.CachedTokens
	}
	if len(chunk.Choices) == 0 {
		return nil
	}
	if fr := chunk.Choices[0].FinishReason; fr != "" {
		a.finishReason = fr
	}
	delta := chunk.Choices[0].Delta
	if delta.Content != "" {
		a.text.WriteString(delta.Content)
		if onChunk != nil {
			if err := onChunk(delta.Content); err != nil {
				return err
			}
		}
	}
	// reasoning_content (chain-of-thought from DeepSeek/Qwen3-style models) is
	// piped to onChunk wrapped in imd/} so ChatHarness can emit "thinking"
	// events; it is deliberately NOT written to text, because it is not answer
	// content.
	if delta.ReasoningContent != "" && onChunk != nil {
		if err := onChunk("imd" + delta.ReasoningContent + "}"); err != nil {
			return err
		}
	}
	a.mergeToolCallFragments(delta.ToolCalls)
	return nil
}

// mergeToolCallFragments appends one frame's tool-call deltas, keyed by index.
// Name and id arrive once; arguments arrive split across many frames.
func (a *openaiStreamAcc) mergeToolCallFragments(frags []openaiToolCallDelta) {
	for _, tc := range frags {
		entry := a.toolCalls[tc.Index]
		if entry == nil {
			entry = &streamingToolCall{}
			a.toolCalls[tc.Index] = entry
		}
		if tc.ID != "" {
			entry.callID = tc.ID
		}
		if tc.Function.Name != "" {
			entry.name = tc.Function.Name
		}
		entry.argsBuf.WriteString(tc.Function.Arguments)
	}
}

// finalizeToolCalls turns accumulated fragments into the response's tool calls.
//
// Iterates the indices that are actually present, in order: tool-call indices
// are ordinals, not a dense range, and the old 0..len-1 walk silently DROPPED
// any index a gateway skipped (indices {0,2} produced one call instead of two,
// with no log line, so the engine believed the model had asked for less than it
// did).
//
// Unparseable arguments are returned as a broken call carrying the raw text
// rather than as a call with nil arguments: nil is indistinguishable from "no
// arguments" and would make the tool fail with a misleading missing-argument
// error.
func (a *openaiStreamAcc) finalizeToolCalls() []ToolCall {
	indexes := sortedToolCallIndexes(a.toolCalls)
	out := make([]ToolCall, 0, len(indexes))
	for _, idx := range indexes {
		entry := a.toolCalls[idx]
		if entry == nil || entry.name == "" {
			continue
		}
		raw := entry.argsBuf.String()
		var args map[string]any
		if len(raw) > 0 {
			if err := json.Unmarshal([]byte(raw), &args); err != nil {
				log.Printf("WARN: openai_provider: malformed tool call args for %s: %v", entry.name, err)
				out = append(out, ToolCall{
					CallID:          entry.callID,
					Name:            entry.name,
					ArgumentsRaw:    raw,
					ArgumentsBroken: true,
				})
				continue
			}
		}
		out = append(out, ToolCall{CallID: entry.callID, Name: entry.name, Arguments: args})
	}
	return out
}
