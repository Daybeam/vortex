package providers

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/daybeam/vortex/config"
	"github.com/daybeam/vortex/pkg/observability"
	"github.com/daybeam/vortex/pkg/safelimits"
)

// ─── Anthropic ───────────────────────────────────────────────────────────────

type AnthropicProvider struct {
	cfg    *config.ProviderConfig
	name   string
	client *http.Client
}

func (p *AnthropicProvider) Name() string { return p.name }

func init() {
	RegisterProviderFactory("anthropic", func(cfg *config.ProviderConfig, _ config.ExternalRuntimes) (Provider, error) {
		return &AnthropicProvider{cfg: cfg, name: cfg.Provider, client: SharedHTTPClient(120 * time.Second)}, nil
	})
}

func (p *AnthropicProvider) StreamComplete(ctx context.Context, req CompleteRequest, onChunk func(string) error) (*ProviderResponse, error) {
	baseURL := p.cfg.BaseURL
	if baseURL == "" {
		baseURL = "https://api.anthropic.com"
	}

	body := map[string]any{
		"model":      req.Model,
		"max_tokens": req.MaxTokens,
		"stream":     true,
	}

	// Handle block-based content for caching (Anthropic)
	if len(req.SystemBlocks) > 0 {
		blocks := make([]map[string]any, len(req.SystemBlocks))
		for i, b := range req.SystemBlocks {
			block := map[string]any{"type": "text", "text": b.Text}
			if b.CacheControl != "" {
				block["cache_control"] = map[string]string{"type": b.CacheControl}
			}
			blocks[i] = block
		}
		body["system"] = blocks
	} else {
		body["system"] = req.System
	}

	if len(req.UserBlocks) > 0 {
		blocks := make([]map[string]any, 0, len(req.UserBlocks)+len(req.Attachments))
		for _, b := range req.UserBlocks {
			block := map[string]any{"type": "text", "text": b.Text}
			if b.CacheControl != "" {
				block["cache_control"] = map[string]string{"type": b.CacheControl}
			}
			blocks = append(blocks, block)
		}
		// Add multimodal attachments (Anthropic)
		for _, att := range req.Attachments {
			data, err := readAttachmentData(att.Path, att.MimeType)
			if err != nil {
				continue
			}
			blocks = append(blocks, map[string]any{
				"type": "image",
				"source": map[string]any{
					"type":       "base64",
					"media_type": att.MimeType,
					"data":       base64.StdEncoding.EncodeToString(data),
				},
			})
		}
		body["messages"] = []map[string]any{{"role": "user", "content": blocks}}
	} else {
		if len(req.Attachments) > 0 {
			blocks := []map[string]any{{"type": "text", "text": req.User}}
			for _, att := range req.Attachments {
				data, err := os.ReadFile(att.Path)
				if err != nil {
					continue
				}
				blocks = append(blocks, map[string]any{
					"type": "image",
					"source": map[string]any{
						"type":       "base64",
						"media_type": att.MimeType,
						"data":       base64.StdEncoding.EncodeToString(data),
					},
				})
			}
			body["messages"] = []map[string]any{{"role": "user", "content": blocks}}
		} else {
			body["messages"] = []map[string]any{{"role": "user", "content": req.User}}
		}
	}
	if req.Temperature != nil {
		body["temperature"] = *req.Temperature
	}
	if len(req.MCPServers) > 0 {
		servers := make([]map[string]any, len(req.MCPServers))
		for i, s := range req.MCPServers {
			entry := map[string]any{"type": "url", "url": s.URL, "name": s.Name}
			if len(s.AllowedTools) > 0 {
				entry["allowed_tools"] = s.AllowedTools
			}
			servers[i] = entry
		}
		body["mcp_servers"] = servers
	}

	data, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/v1/messages", bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("x-api-key", p.cfg.ResolveAPIKey(req.Secrets))
	httpReq.Header.Set("anthropic-version", "2023-06-01")
	httpReq.Header.Set("anthropic-beta", "prompt-caching-2024-07-31")
	httpReq.Header.Set("content-type", "application/json")
	if tid := observability.GetTraceID(ctx); tid != "" {
		httpReq.Header.Set("x-trace-id", tid)
	}
	if sid := observability.GetSpanID(ctx); sid != "" {
		httpReq.Header.Set("x-span-id", sid)
	}

	resp, err := p.client.Do(httpReq)
	if err != nil {
		// sanitizeError strips a ?key=... query parameter and the API key from the
		// URL/error text before it reaches a log line or a step's LastError
		// (audit U2, 2026-12-22: this path returned the raw *url.Error).
		return nil, sanitizeError(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, safelimits.MaxErrorBody)) // audit H1: cap error body
		if resp.StatusCode == 429 {
			return nil, &RateLimitError{Msg: string(b), RetryAfter: parseRetryAfter(resp.Header)}
		}
		if resp.StatusCode == 400 {
			return nil, classifyBadRequest(b)
		}
		return nil, &ProviderError{Msg: fmt.Sprintf("HTTP %d: %s", resp.StatusCode, string(b))}
	}

	var fullText strings.Builder
	var stopReason string
	var cacheWrite, cacheRead int
	var promptTokens, completionTokens int
	toolAcc := &anthropicToolAccum{}

	// Bounded line scanning (audit U2, 2026-12-22). This used to be
	// bufio.Reader.ReadBytes('\n'), which grows without limit: a relay that opens
	// the stream and never emits a newline drove the reader to allocate until the
	// process died. 1 MB per SSE line is far above any real frame; anything larger
	// is a broken or hostile stream, and the scanner reports it as an error rather
	// than an OOM.
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	sawTerminal := false
	for scanner.Scan() {
		line := scanner.Bytes()
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		// SSE allows an optional space after "data:". Relays in front of Anthropic
		// emit both forms; requiring "data: " dropped every frame and looked like
		// an empty response.
		payload := bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
		if len(payload) == 0 {
			continue
		}
		if bytes.Equal(payload, []byte("[DONE]")) {
			sawTerminal = true
			break
		}
		var event map[string]any
		if err := json.Unmarshal(payload, &event); err != nil {
			continue
		}
		if event["type"] == "message_stop" {
			sawTerminal = true
		}

		switch event["type"] {
		case "content_block_start", "content_block_delta", "content_block_stop":
			if err := toolAcc.handleBlockEvent(event, onChunk, &fullText); err != nil {
				return nil, err
			}
		case "message_delta":
			if delta, ok := event["delta"].(map[string]any); ok {
				if sr, ok := delta["stop_reason"].(string); ok {
					stopReason = sr
				}
			}
			// A stop_reason means the model finished its answer, whatever the
			// transport does next. Relays routinely end the stream right after this
			// frame without emitting message_stop, so treating message_stop as the
			// only valid terminator would flag every such turn as truncated.
			// Truncation is specifically "ended before any stop_reason".
			if stopReason != "" {
				sawTerminal = true
			}
			if usage, ok := event["usage"].(map[string]any); ok {
				// Anthropic reports input_tokens on message_start and output_tokens
				// on message_delta, and omits fields it is not updating — see
				// applyAnthropicUsage for why each is written only when present.
				applyAnthropicUsage(usage, &promptTokens, &completionTokens, &cacheWrite, &cacheRead)
			}
		case "message_start":
			// Anthropic's message_start carries the input-token count and the
			// cache counters; message_delta later carries output_tokens.
			if msg, ok := event["message"].(map[string]any); ok {
				if usage, ok := msg["usage"].(map[string]any); ok {
					applyAnthropicUsage(usage, &promptTokens, &completionTokens, &cacheWrite, &cacheRead)
				}
			}
		}
	}

	// A stream that ends without message_stop (or [DONE]) was cut short by the
	// relay. Returning it as a successful response made a truncated answer look
	// complete — and the caller had already paid for it. Report it instead.
	//
	// The error names the byte count, not the text: error strings travel into
	// step LastError, logs and the observability event stream, and model output
	// can contain anything the prompt contained.
	if serr := scanner.Err(); serr != nil {
		return nil, &ProviderError{Msg: fmt.Sprintf(
			"anthropic stream read failed after %d byte(s) of text (truncated): %v",
			fullText.Len(), sanitizeError(serr))}
	}
	if !sawTerminal {
		return nil, &ProviderError{Msg: fmt.Sprintf(
			"anthropic stream ended without message_stop after %d byte(s) of text (truncated by the relay)",
			fullText.Len())}
	}

	return &ProviderResponse{
		Text:             fullText.String(),
		ToolCalls:        toolAcc.calls,
		StopReason:       stopReason,
		PromptTokens:     promptTokens,
		CompletionTokens: completionTokens,
		CacheWriteTokens: cacheWrite,
		CacheReadTokens:  cacheRead,
	}, nil
}

// anthropicToolAccum accumulates streamed tool_use blocks across SSE events.
//
// Extracted from StreamComplete (2026-12-22) when the U2 hardening pushed that
// function past its frozen size-gate budget: the event interpretation is a
// self-contained state machine, while the transport/termination logic is not, so
// this is a real seam rather than a line-count split.
type anthropicToolAccum struct {
	current *ToolCall
	input   strings.Builder
	calls   []ToolCall
}

// handleBlockEvent applies one content_block_* event. Text deltas are forwarded
// to onChunk, which callers may pass nil (core/spawner_sieve_turn.go asks for a
// best-effort answer with no streaming sink) — a nil func call panics, so it is
// guarded here, once, instead of at every call site.
func (a *anthropicToolAccum) handleBlockEvent(event map[string]any, onChunk func(string) error, text *strings.Builder) error {
	switch event["type"] {
	case "content_block_start":
		block, ok := event["content_block"].(map[string]any)
		if !ok || block["type"] != "tool_use" {
			return nil
		}
		a.current = &ToolCall{}
		if id, ok := block["id"].(string); ok {
			a.current.CallID = id
		}
		if name, ok := block["name"].(string); ok {
			a.current.Name = name
		}
		a.input.Reset()
	case "content_block_delta":
		delta, ok := event["delta"].(map[string]any)
		if !ok {
			return nil
		}
		switch delta["type"] {
		case "text_delta":
			chunk, ok := delta["text"].(string)
			if !ok {
				return nil
			}
			text.WriteString(chunk)
			if onChunk != nil {
				return onChunk(chunk)
			}
		case "input_json_delta":
			if partial, ok := delta["partial_json"].(string); ok {
				a.input.WriteString(partial)
			}
		}
	case "content_block_stop":
		if a.current == nil {
			return nil
		}
		var args map[string]any
		if err := json.Unmarshal([]byte(a.input.String()), &args); err != nil {
			fmt.Fprintf(os.Stderr, "[anthropic] unmarshal tool call args: %v\n", err)
		}
		if args == nil {
			args = make(map[string]any)
		}
		a.current.Arguments = args
		a.calls = append(a.calls, *a.current)
		a.current = nil
	}
	return nil
}

// applyAnthropicUsage copies whichever token counters the frame carries.
//
// Anthropic reports input_tokens on message_start and output_tokens on
// message_delta, and omits fields it is not updating. Before 2026-10-20 only the
// cache counters were read, which made a streaming call report cache_read >
// prompt (prompt stayed 0) — a self-contradicting record that rendered the cost
// sentinel and outer-ring accounting meaningless. Writing each field only when
// present is what keeps a partial frame from zeroing an earlier value.
func applyAnthropicUsage(usage map[string]any, prompt, completion, cacheWrite, cacheRead *int) {
	if pt, ok := usage["input_tokens"].(float64); ok {
		*prompt = int(pt)
	}
	if ct, ok := usage["output_tokens"].(float64); ok {
		*completion = int(ct)
	}
	if cw, ok := usage["cache_creation_input_tokens"].(float64); ok {
		*cacheWrite = int(cw)
	}
	if cr, ok := usage["cache_read_input_tokens"].(float64); ok {
		*cacheRead = int(cr)
	}
}

func (p *AnthropicProvider) Complete(ctx context.Context, req CompleteRequest) (*ProviderResponse, error) {
	baseURL := p.cfg.BaseURL
	if baseURL == "" {
		baseURL = "https://api.anthropic.com"
	}

	body := map[string]any{
		"model":      req.Model,
		"max_tokens": req.MaxTokens,
	}

	// Handle block-based content for caching (Anthropic)
	if len(req.SystemBlocks) > 0 {
		blocks := make([]map[string]any, len(req.SystemBlocks))
		for i, b := range req.SystemBlocks {
			block := map[string]any{"type": "text", "text": b.Text}
			if b.CacheControl != "" {
				block["cache_control"] = map[string]string{"type": b.CacheControl}
			}
			blocks[i] = block
		}
		body["system"] = blocks
	} else {
		body["system"] = req.System
	}

	if len(req.UserBlocks) > 0 {
		blocks := make([]map[string]any, 0, len(req.UserBlocks)+len(req.Attachments))
		for _, b := range req.UserBlocks {
			block := map[string]any{"type": "text", "text": b.Text}
			if b.CacheControl != "" {
				block["cache_control"] = map[string]string{"type": b.CacheControl}
			}
			blocks = append(blocks, block)
		}
		// Add multimodal attachments (Anthropic)
		for _, att := range req.Attachments {
			data, err := readAttachmentData(att.Path, att.MimeType)
			if err != nil {
				continue
			}
			blocks = append(blocks, map[string]any{
				"type": "image",
				"source": map[string]any{
					"type":       "base64",
					"media_type": att.MimeType,
					"data":       base64.StdEncoding.EncodeToString(data),
				},
			})
		}
		body["messages"] = []map[string]any{{"role": "user", "content": blocks}}
	} else {
		if len(req.Attachments) > 0 {
			blocks := []map[string]any{{"type": "text", "text": req.User}}
			for _, att := range req.Attachments {
				data, err := os.ReadFile(att.Path)
				if err != nil {
					continue
				}
				blocks = append(blocks, map[string]any{
					"type": "image",
					"source": map[string]any{
						"type":       "base64",
						"media_type": att.MimeType,
						"data":       base64.StdEncoding.EncodeToString(data),
					},
				})
			}
			body["messages"] = []map[string]any{{"role": "user", "content": blocks}}
		} else {
			body["messages"] = []map[string]any{{"role": "user", "content": req.User}}
		}
	}
	if req.Temperature != nil {
		body["temperature"] = *req.Temperature
	}
	if len(req.MCPServers) > 0 {
		servers := make([]map[string]any, len(req.MCPServers))
		for i, s := range req.MCPServers {
			entry := map[string]any{"type": "url", "url": s.URL, "name": s.Name}
			if len(s.AllowedTools) > 0 {
				entry["allowed_tools"] = s.AllowedTools
			}
			servers[i] = entry
		}
		body["mcp_servers"] = servers
	}

	respBody, status, headers, err := p.post(ctx, baseURL+"/v1/messages", body, map[string]string{
		"x-api-key":         p.cfg.ResolveAPIKey(req.Secrets),
		"anthropic-version": "2023-06-01",
		"anthropic-beta":    "prompt-caching-2024-07-31",
		"content-type":      "application/json",
	})
	if err != nil {
		return nil, err
	}
	if status == 429 {
		return nil, &RateLimitError{Msg: string(respBody), RetryAfter: parseRetryAfter(headers)}
	}
	if status == 400 {
		return nil, classifyBadRequest(respBody)
	}
	if status >= 400 {
		return nil, &ProviderError{Msg: fmt.Sprintf("HTTP %d: %s", status, respBody)}
	}

	var resp struct {
		Content []struct {
			Type  string         `json:"type"`
			Text  string         `json:"text"`
			ID    string         `json:"id"`
			Name  string         `json:"name"`
			Input map[string]any `json:"input"`
		} `json:"content"`
		StopReason string `json:"stop_reason"`
		Usage      struct {
			InputTokens              int `json:"input_tokens"`
			OutputTokens             int `json:"output_tokens"`
			CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
			CacheReadInputTokens     int `json:"cache_read_input_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(respBody, &resp); err != nil {
		return nil, &ProviderError{Msg: "failed to parse response: " + err.Error()}
	}

	var text strings.Builder
	var toolCalls []ToolCall
	for _, c := range resp.Content {
		if c.Type == "text" {
			text.WriteString(c.Text)
		} else if c.Type == "tool_use" {
			toolCalls = append(toolCalls, ToolCall{
				CallID:    c.ID,
				Name:      c.Name,
				Arguments: c.Input,
			})
		}
	}

	return &ProviderResponse{
		Text:             text.String(),
		ToolCalls:        toolCalls,
		StopReason:       resp.StopReason,
		PromptTokens:     resp.Usage.InputTokens,
		CompletionTokens: resp.Usage.OutputTokens,
		CacheWriteTokens: resp.Usage.CacheCreationInputTokens,
		CacheReadTokens:  resp.Usage.CacheReadInputTokens,
	}, nil
}

func (p *AnthropicProvider) Embed(ctx context.Context, text string) ([]float32, error) {
	return nil, fmt.Errorf("embeddings not supported by AnthropicProvider native API")
}
