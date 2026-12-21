package providers

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/daybeam/vortex/config"
	"github.com/daybeam/vortex/pkg/interfaces"
	"github.com/daybeam/vortex/pkg/observability"
	"github.com/daybeam/vortex/pkg/safelimits"
)

// getOpenAIEndpoint normalizes OpenAI-compatible base URLs and appends a path suffix.
// It is tolerant of base URLs that already end with /v1.
func getOpenAIEndpoint(baseURL, suffix string) string {
	if baseURL == "" {
		baseURL = "https://api.openai.com"
	}
	baseURL = strings.TrimRight(baseURL, "/")
	if strings.HasSuffix(baseURL, "/v1") {
		baseURL = strings.TrimSuffix(baseURL, "/v1")
	}
	return baseURL + suffix
}

// ─── OpenAI ───────────────────────────────────────────────────────────────

type OpenAIProvider struct {
	cfg    *config.ProviderConfig
	name   string
	client *http.Client
}

func (p *OpenAIProvider) Name() string { return p.name }

// ListModels calls the OpenAI-compatible GET /v1/models endpoint.
// Implements interfaces.ModelLister.
func (p *OpenAIProvider) ListModels(ctx context.Context) ([]interfaces.ModelInfo, error) {
	url := getOpenAIEndpoint(p.cfg.BaseURL, "/v1/models")

	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("build models request: %w", err)
	}
	if p.cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.cfg.APIKey)
	}

	resp, err := p.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("models request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("models endpoint returned HTTP %d: %s", resp.StatusCode, string(body))
	}

	var result struct {
		Data []struct {
			ID      string `json:"id"`
			OwnedBy string `json:"owned_by"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("decode models response: %w", err)
	}

	models := make([]interfaces.ModelInfo, 0, len(result.Data))
	for _, m := range result.Data {
		if m.ID == "" {
			continue
		}
		mi := interfaces.ModelInfo{ID: m.ID, Name: m.ID}
		if m.OwnedBy != "" {
			mi.Metadata = map[string]any{"owned_by": m.OwnedBy}
		}
		models = append(models, mi)
	}
	return models, nil
}

// disableThinking reports whether the request body should carry
// `chat_template_kwargs: {"enable_thinking": false}`.
//
// Thinking models (e.g. Qwen3.5-4B) put their chain-of-thought into the
// response's `reasoning_content` field, leaving `content` EMPTY. The engine then
// parses an empty body, and on a parse failure the spawner spin-breaker path
// (EVAL_ANTI_OVERFITTING P1) burns the whole turn budget before giving up.
//
// Off by default: Qwen3-4B-Instruct-2507 is a non-thinking model, and injecting
// this field there would only add an unnecessary variable to the qwen3 run.
//
// Migrated from sync.OnceValue to atomic.Bool for hot-reload support.
// See docs/completed/2026-10-17/ENV_MIGRATION_HOT_RELOAD_DESIGN.md.
var disableThinkingFlag atomic.Bool
var debugEnabledFlag atomic.Bool

func init() {
	v := strings.TrimSpace(os.Getenv("VORTEX_DISABLE_THINKING"))
	if v == "1" || strings.EqualFold(v, "true") || strings.EqualFold(v, "yes") {
		disableThinkingFlag.Store(true)
	}
	if os.Getenv("VORTEX_DEBUG") != "" {
		debugEnabledFlag.Store(true)
	}

	openaiFactory := func(cfg *config.ProviderConfig, _ config.ExternalRuntimes) (Provider, error) {
		return &OpenAIProvider{cfg: cfg, name: cfg.Provider, client: SharedHTTPClient(300 * time.Second)}, nil
	}
	for _, proto := range []string{"openai", "deepseek", "sensenova", "sentimes", "together", "groq"} {
		RegisterProviderFactory(proto, openaiFactory)
	}
}

// SetDisableThinking toggles the disable_thinking flag at runtime.
// Called at startup and on config hot-reload.
func SetDisableThinking(disabled bool) { disableThinkingFlag.Store(disabled) }

// SetDebugEnabled toggles the debug probe flag at runtime.
// Called at startup and on config hot-reload.
func SetDebugEnabled(enabled bool) { debugEnabledFlag.Store(enabled) }

func (p *OpenAIProvider) StreamComplete(ctx context.Context, req CompleteRequest, onChunk func(string) error) (*ProviderResponse, error) {
	chatURL := getOpenAIEndpoint(p.cfg.BaseURL, "/v1/chat/completions")

	// v26 probe: request-shape forensics at provider entry
	if debugEnabledFlag.Load() {
		_nt := 0
		for _, s := range req.MCPServers {
			_nt += len(s.Tools)
		}
		log.Printf("[PROBE] StreamComplete model=%q sys=%dB usr=%dB mcpTools=%d constraints=%v forceTool=%v attachments=%d",
			req.Model, len(req.System), len(req.User), _nt, req.Constraints, req.ForceToolCall, len(req.Attachments))
	}

	userContent := any(req.User)
	if len(req.Attachments) > 0 {
		parts := []map[string]any{
			{"type": "text", "text": req.User},
		}
		for _, att := range req.Attachments {
			data, err := readAttachmentData(att.Path, att.MimeType)
			if err != nil {
				log.Printf("WARN: openai_provider: failed to read attachment %s: %v", att.Path, err)
				continue
			}
			parts = append(parts, map[string]any{
				"type": "image_url",
				"image_url": map[string]any{
					"url": fmt.Sprintf("data:%s;base64,%s", att.MimeType, base64.StdEncoding.EncodeToString(data)),
				},
			})
		}
		userContent = parts
	}

	body := map[string]any{
		"model":      req.Model,
		"max_tokens": req.MaxTokens,
		"stream":     true,
		"stream_options": map[string]any{
			"include_usage": true,
		},
		"messages": []map[string]any{
			{"role": "system", "content": req.System},
			{"role": "user", "content": userContent},
		},
	}
	if req.Temperature != nil {
		body["temperature"] = *req.Temperature
	}
	if req.FrequencyPenalty != nil {
		body["frequency_penalty"] = *req.FrequencyPenalty
	}

	// VORTEX_DISABLE_THINKING=1 → makes thinking models (Qwen3.5-4B) give content directly,
	// avoiding parsing empty string triggering P1 spin. Off by default (qwen3-4b is a non-thinking model).
	if disableThinkingFlag.Load() {
		body["chat_template_kwargs"] = map[string]any{"enable_thinking": false}
	}

	if len(req.MCPServers) > 0 {
		var tools []map[string]any
		seen := make(map[string]bool)
		for _, s := range req.MCPServers {
			for _, t := range s.Tools {
				if seen[t.Name] {
					continue
				}
				seen[t.Name] = true
				tools = append(tools, map[string]any{
					"type": "function",
					"function": map[string]any{
						"name":        t.Name,
						"description": t.Description,
						"parameters":  t.InputSchema,
					},
				})
			}
		}
		if len(tools) > 0 {
			body["tools"] = tools
		}
	}

	data, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, chatURL, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Authorization", "Bearer "+p.cfg.ResolveAPIKey(req.Secrets))
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	if tid := observability.GetTraceID(ctx); tid != "" {
		httpReq.Header.Set("x-trace-id", tid)
	}
	if sid := observability.GetSpanID(ctx); sid != "" {
		httpReq.Header.Set("x-span-id", sid)
	}

	httpResp, err := p.client.Do(httpReq)
	if err != nil {
		return nil, sanitizeError(err)
	}
	defer httpResp.Body.Close()

	if httpResp.StatusCode == 429 {
		b, _ := io.ReadAll(io.LimitReader(httpResp.Body, safelimits.MaxErrorBody)) // audit H1: cap error body at 1MB
		return nil, &RateLimitError{Msg: string(b), RetryAfter: parseRetryAfter(httpResp.Header)}
	}
	if httpResp.StatusCode == 400 {
		b, _ := io.ReadAll(io.LimitReader(httpResp.Body, safelimits.MaxErrorBody)) // audit H1
		return nil, classifyBadRequest(b)
	}
	if httpResp.StatusCode >= 400 {
		b, _ := io.ReadAll(io.LimitReader(httpResp.Body, safelimits.MaxErrorBody)) // audit H1
		return nil, &ProviderError{Msg: fmt.Sprintf("HTTP %d: %s", httpResp.StatusCode, b)}
	}

	var fullText strings.Builder
	toolCallMap := make(map[int]*streamingToolCall)
	var streamPromptTokens, streamCompletionTokens, streamCachedTokens int
	// finish_reason is only sent on the frame that closes the message. Last
	// non-empty value wins: some gateways emit "" on intermediate frames.
	var streamFinishReason string

	// M-8: Use scanner.Bytes() instead of scanner.Text() to avoid a
	// string allocation + []byte(string) copy per SSE chunk. Bytes()
	// returns a slice valid only until the next Scan() call, which is
	// safe here because payload is consumed immediately by json.Unmarshal.
	scanner := bufio.NewScanner(httpResp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 || !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		// SSE allows an optional space after the colon. Some OpenAI-compatible
		// gateways (Ant Ling among them) emit `data:{...}` and `data:[DONE]`
		// without it. Requiring "data: " silently drops every frame, so
		// StreamComplete sees an empty reply and falls back to a second,
		// non-streaming request -- one extra provider call per turn, and a
		// turn budget that is spent twice as fast as the caller realises.
		// TrimSpace also absorbs the CRLF/tab variants seen from proxies.
		payload := bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
		if bytes.Equal(payload, []byte("[DONE]")) {
			break
		}

		var chunk struct {
			Choices []struct {
				Delta struct {
					Content          string `json:"content"`
					ReasoningContent string `json:"reasoning_content"`
					ToolCalls        []struct {
						Index    int    `json:"index"`
						ID       string `json:"id"`
						Type     string `json:"type"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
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
		if err := json.Unmarshal(payload, &chunk); err != nil {
			continue
		}
		// Extract usage before the choices early-continue: the final
		// streaming frame (with stream_options.include_usage=true) has
		// usage but empty choices — without this check it would be skipped.
		if chunk.Usage.PromptTokens > 0 || chunk.Usage.CompletionTokens > 0 {
			streamPromptTokens = chunk.Usage.PromptTokens
			streamCompletionTokens = chunk.Usage.CompletionTokens
			streamCachedTokens = chunk.Usage.PromptTokensDetails.CachedTokens
		}
		if len(chunk.Choices) == 0 {
			continue
		}

		if fr := chunk.Choices[0].FinishReason; fr != "" {
			streamFinishReason = fr
		}
		delta := chunk.Choices[0].Delta
		if delta.Content != "" {
			fullText.WriteString(delta.Content)
			if onChunk != nil {
				if err := onChunk(delta.Content); err != nil {
					return nil, err
				}
			}
		}
		// Pipe reasoning_content (chain-of-thought from thinking models like
		// DeepSeek/Qwen3) to onChunk wrapped in imd/} tags so the ChatHarness
		// can separate it from content and emit "thinking" events. This enables
		// Telegram/web clients to display reasoning collapsibly. Not written to
		// fullText — it's not the actual response content, just internal reasoning.
		if delta.ReasoningContent != "" {
			if onChunk != nil {
				if err := onChunk("imd" + delta.ReasoningContent + "}"); err != nil {
					return nil, err
				}
			}
		}
		for _, tc := range delta.ToolCalls {
			entry := toolCallMap[tc.Index]
			if entry == nil {
				entry = &streamingToolCall{}
				toolCallMap[tc.Index] = entry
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
	if err := scanner.Err(); err != nil {
		// audit H6: return both partial text and error so callers can detect
		// truncation instead of silently treating partial output as complete.
		return &ProviderResponse{Text: fullText.String()}, &ProviderError{Msg: "stream read error (partial result): " + err.Error()}
	}

	var toolCalls []ToolCall
	for i := 0; i < len(toolCallMap); i++ {
		entry := toolCallMap[i]
		if entry == nil || entry.name == "" {
			continue
		}
		var args map[string]any
		if entry.argsBuf.Len() > 0 {
			if err := json.Unmarshal([]byte(entry.argsBuf.String()), &args); err != nil {
				log.Printf("WARN: openai_provider: malformed tool call args for %s: %v", entry.name, err)
			}
		}
		toolCalls = append(toolCalls, ToolCall{
			CallID:    entry.callID,
			Name:      entry.name,
			Arguments: args,
		})
	}

	text := fullText.String()
	if text == "" && len(toolCalls) == 0 {
		log.Printf("WARN: openai_provider: streaming returned empty response, falling back to non-streaming Complete")
		return p.Complete(ctx, req)
	}

	return &ProviderResponse{
		Text:             text,
		ToolCalls:        toolCalls,
		StopReason:       streamFinishReason,
		PromptTokens:     streamPromptTokens,
		CompletionTokens: streamCompletionTokens,
		CacheReadTokens:  streamCachedTokens,
	}, nil
}

type streamingToolCall struct {
	callID  string
	name    string
	argsBuf strings.Builder
}

func (p *OpenAIProvider) Complete(ctx context.Context, req CompleteRequest) (*ProviderResponse, error) {
	chatURL := getOpenAIEndpoint(p.cfg.BaseURL, "/v1/chat/completions")

	userContent := any(req.User)
	if len(req.Attachments) > 0 {
		parts := []map[string]any{
			{"type": "text", "text": req.User},
		}
		for _, att := range req.Attachments {
			data, err := readAttachmentData(att.Path, att.MimeType)
			if err != nil {
				log.Printf("WARN: openai_provider: failed to read attachment %s: %v", att.Path, err)
				continue
			}
			parts = append(parts, map[string]any{
				"type": "image_url",
				"image_url": map[string]any{
					"url": fmt.Sprintf("data:%s;base64,%s", att.MimeType, base64.StdEncoding.EncodeToString(data)),
				},
			})
		}
		userContent = parts
	}

	body := map[string]any{
		"model":      req.Model,
		"max_tokens": req.MaxTokens,
		"messages": []map[string]any{
			{"role": "system", "content": req.System},
			{"role": "user", "content": userContent},
		},
	}
	if req.Temperature != nil {
		body["temperature"] = *req.Temperature
	}
	if req.FrequencyPenalty != nil {
		body["frequency_penalty"] = *req.FrequencyPenalty
	}

	// VORTEX_DISABLE_THINKING=1 → same as above, non-streaming path must also include it (otherwise Q3.5 can still parse empty string).
	if disableThinkingFlag.Load() {
		body["chat_template_kwargs"] = map[string]any{"enable_thinking": false}
	}

	// Native Tools Support
	if len(req.MCPServers) > 0 {
		var tools []map[string]any
		seen := make(map[string]bool) // FIX (2026-07-14): re-apply F8 dedup (regressed) - avoid duplicate tool names across MCPs
		for _, s := range req.MCPServers {
			for _, t := range s.Tools {
				if seen[t.Name] {
					continue
				}
				seen[t.Name] = true
				tools = append(tools, map[string]any{
					"type": "function",
					"function": map[string]any{
						"name":        t.Name,
						"description": t.Description,
						"parameters":  t.InputSchema,
					},
				})
			}
		}
		if len(tools) > 0 {
			body["tools"] = tools
		}
	}

	respBody, status, headers, err := p.post(ctx, chatURL, body, map[string]string{
		"Authorization": "Bearer " + p.cfg.ResolveAPIKey(req.Secrets),
		"Content-Type":  "application/json",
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
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content   string `json:"content"`
				ToolCalls []struct {
					ID       string `json:"id"`
					Type     string `json:"type"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			PromptTokens        int `json:"prompt_tokens"`
			CompletionTokens    int `json:"completion_tokens"`
			PromptTokensDetails struct {
				CachedTokens int `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(respBody, &resp); err != nil {
		return nil, &ProviderError{Msg: "failed to parse response: " + err.Error()}
	}
	if len(resp.Choices) == 0 {
		return nil, &ProviderError{Msg: "no choices in response"}
	}

	msg := resp.Choices[0].Message
	var toolCalls []ToolCall
	for _, tc := range msg.ToolCalls {
		if tc.Type == "function" {
			var args map[string]any
			if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
				log.Printf("[openai] unmarshal tool call args: %v", err)
			}
			toolCalls = append(toolCalls, ToolCall{
				CallID:    tc.ID,
				Name:      tc.Function.Name,
				Arguments: args,
			})
		}
	}

	return &ProviderResponse{
		Text:             msg.Content,
		ToolCalls:        toolCalls,
		StopReason:       resp.Choices[0].FinishReason,
		PromptTokens:     resp.Usage.PromptTokens,
		CompletionTokens: resp.Usage.CompletionTokens,
		CacheReadTokens:  resp.Usage.PromptTokensDetails.CachedTokens,
	}, nil
}

func (p *OpenAIProvider) Embed(ctx context.Context, text string) ([]float32, error) {
	embedURL := getOpenAIEndpoint(p.cfg.BaseURL, "/v1/embeddings")

	model := p.cfg.EmbeddingModel
	if model == "" {
		model = "text-embedding-3-small"
	}

	body := map[string]any{
		"model": model,
		"input": text,
	}

	respBody, status, headers, err := p.post(ctx, embedURL, body, map[string]string{
		"Authorization": "Bearer " + p.cfg.ResolveAPIKey(nil),
		"Content-Type":  "application/json",
	})
	if err != nil {
		return nil, err
	}
	if status == 429 {
		return nil, &RateLimitError{Msg: string(respBody), RetryAfter: parseRetryAfter(headers)}
	}
	if status >= 400 {
		return nil, &ProviderError{Msg: fmt.Sprintf("HTTP %d: %s", status, respBody)}
	}

	var resp struct {
		Data []struct {
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.Unmarshal(respBody, &resp); err != nil {
		return nil, &ProviderError{Msg: "failed to parse response: " + err.Error()}
	}
	if len(resp.Data) == 0 {
		return nil, &ProviderError{Msg: "no embedding in response"}
	}
	return resp.Data[0].Embedding, nil
}
