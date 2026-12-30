package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/daybeam/vortex/pkg/observability"
	"github.com/daybeam/vortex/pkg/safelimits"
)

// ─── Shared HTTP helper ────────────────────────────────────────────────────

// audit H-2 (P-N3): shared transport with tuned connection pooling.
// Go's http.DefaultTransport sets MaxIdleConnsPerHost=2, causing TLS churn
// under concurrency (10 parallel steps × LLM calls to the same endpoint).
// This shared transport reuses up to 100 idle connections per host.
var sharedHTTPTransport = &http.Transport{
	MaxIdleConnsPerHost: 100,
	MaxIdleConns:        200,
	IdleConnTimeout:     90 * time.Second,
	// audit S3 (2026-12-22): a relay that accepts the connection and then says
	// nothing (or stalls mid-handshake) held the goroutine for as long as the
	// caller's overall Client timeout allowed — which for streaming calls is very
	// long. These bound the two phases independently.
	TLSHandshakeTimeout:   15 * time.Second,
	ResponseHeaderTimeout: 60 * time.Second,
}

// SharedHTTPClient returns an *http.Client using the shared pooled transport.
// Callers should set their own Timeout; the transport is reused.
func SharedHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout:       timeout,
		Transport:     sharedHTTPTransport,
		CheckRedirect: RefuseCrossOriginRedirect,
	}
}

// RefuseCrossOriginRedirect blocks a redirect that leaves the original origin.
//
// audit S3 (2026-12-22): net/http strips Authorization, Cookie and
// WWW-Authenticate when a redirect changes host — but it does NOT know about
// x-api-key (Anthropic) or x-goog-api-key (Gemini), which are the credentials
// three of our providers actually send. Without this check, a malicious relay
// answering 307/308 with a Location of its own choosing collects the very key it
// was proxying. Same-origin redirects stay allowed, with a hop budget, because
// some gateways legitimately redirect internally.
//
// The error names hosts only — never the URL, whose query string can carry a key.
func RefuseCrossOriginRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return fmt.Errorf("stopped after %d redirects", len(via))
	}
	origin := via[0].URL
	if req.URL.Scheme == origin.Scheme && req.URL.Host == origin.Host {
		return nil
	}
	return fmt.Errorf("refusing cross-origin redirect %s://%s -> %s://%s: provider credentials would follow",
		origin.Scheme, origin.Host, req.URL.Scheme, req.URL.Host)
}

type httpDoer interface {
	Do(*http.Request) (*http.Response, error)
}

var sanitizeKeyRe = regexp.MustCompile(`([?&](?:key|api_key|token)=)[^&\s"']+`)

func sanitizeError(err error) error {
	if err == nil {
		return nil
	}
	msg := sanitizeKeyRe.ReplaceAllString(err.Error(), "${1}***")
	return fmt.Errorf("%s", msg)
}

func doPost(ctx context.Context, client httpDoer, url string, body map[string]any, headers map[string]string) ([]byte, int, http.Header, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return nil, 0, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(data))
	if err != nil {
		return nil, 0, nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	if tid := observability.GetTraceID(ctx); tid != "" {
		req.Header.Set("x-trace-id", tid)
	}
	if sid := observability.GetSpanID(ctx); sid != "" {
		req.Header.Set("x-span-id", sid)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, nil, sanitizeError(err)
	}
	defer resp.Body.Close()
	// audit H1: cap to prevent OOM from unbounded provider responses
	b, err := io.ReadAll(io.LimitReader(resp.Body, safelimits.MaxResponseBody))
	return b, resp.StatusCode, resp.Header, err
}

func parseRetryAfter(header http.Header) int {
	val := header.Get("Retry-After")
	if val == "" {
		return 0
	}
	// Try parsing as seconds
	if sec, err := strconv.Atoi(val); err == nil {
		return sec
	}
	// Try parsing as HTTP date
	if t, err := http.ParseTime(val); err == nil {
		sec := int(time.Until(t).Seconds())
		if sec < 0 {
			return 0
		}
		return sec
	}
	return 0
}

// Attach post method to each provider using the shared helper
func (p *AnthropicProvider) post(ctx context.Context, url string, body map[string]any, headers map[string]string) ([]byte, int, http.Header, error) {
	return doPost(ctx, p.client, url, body, headers)
}
func (p *OpenAIProvider) post(ctx context.Context, url string, body map[string]any, headers map[string]string) ([]byte, int, http.Header, error) {
	return doPost(ctx, p.client, url, body, headers)
}
func (p *GeminiProvider) post(ctx context.Context, url string, body map[string]any, headers map[string]string) ([]byte, int, http.Header, error) {
	return doPost(ctx, p.client, url, body, headers)
}
func (p *OllamaProvider) post(ctx context.Context, url string, body map[string]any, headers map[string]string) ([]byte, int, http.Header, error) {
	return doPost(ctx, p.client, url, body, headers)
}

func (p *AnthropicProvider) CountTokens(ctx context.Context, text string) (int, error) {
	// FIX (2026-07-08): previously a flat len(text)/4 heuristic. Anthropic
	// exposes a real /v1/messages/count_tokens endpoint (same request shape
	// as /v1/messages minus max_tokens); use it when a model is configured,
	// and fall back to the CJK-aware estimateTokens heuristic on any
	// transport/parse failure so a transient API hiccup can't hard-fail
	// core/context_manager.go's compression Audit() decision.
	model := p.cfg.Model
	if model == "" {
		return estimateTokens(text), nil
	}

	baseURL := p.cfg.BaseURL
	if baseURL == "" {
		baseURL = "https://api.anthropic.com"
	}

	body := map[string]any{
		"model":    model,
		"messages": []map[string]string{{"role": "user", "content": text}},
	}
	respBody, status, _, err := p.post(ctx, baseURL+"/v1/messages/count_tokens", body, map[string]string{
		"x-api-key":         p.cfg.ResolveAPIKey(nil),
		"anthropic-version": "2023-06-01",
		"content-type":      "application/json",
	})
	if err != nil || status >= 400 {
		return estimateTokens(text), nil
	}

	var resp struct {
		InputTokens int `json:"input_tokens"`
	}
	if err := json.Unmarshal(respBody, &resp); err != nil || resp.InputTokens == 0 {
		return estimateTokens(text), nil
	}
	return resp.InputTokens, nil
}

func (p *OpenAIProvider) CountTokens(ctx context.Context, text string) (int, error) {
	// FIX (2026-07-08): CJK-aware estimate instead of flat len(text)/4.
	// OpenAI doesn't expose a lightweight server-side token-counting
	// endpoint (tiktoken is normally used client-side, which would pull in
	// a real BPE tokenizer dependency); estimateTokens is the pragmatic
	// middle ground until that's worth the dependency weight.
	return estimateTokens(text), nil
}

func (p *GeminiProvider) CountTokens(ctx context.Context, text string) (int, error) {
	apiKey := p.cfg.ResolveAPIKey(nil)
	model := p.cfg.Model
	if after, ok := strings.CutPrefix(model, "models/"); ok {
		model = after
	}
	url := fmt.Sprintf(
		"https://generativelanguage.googleapis.com/v1beta/models/%s:countTokens",
		model,
	)

	body := map[string]any{
		"contents": []map[string]any{
			{
				"role": "user",
				"parts": []map[string]any{
					{"text": text},
				},
			},
		},
	}

	respBody, status, _, err := p.post(ctx, url, body, map[string]string{
		"Content-Type":   "application/json",
		"x-goog-api-key": apiKey,
	})
	// FIX (2026-07-08): previously any transport/HTTP error here propagated
	// all the way up through core/context_manager.go's Audit(), which would
	// hard-fail the whole compression decision (and therefore, depending on
	// the caller, the task) over what's usually a transient token-counting
	// hiccup. Degrade to the CJK-aware estimateTokens heuristic instead.
	if err != nil || status >= 400 {
		return estimateTokens(text), nil
	}

	var resp struct {
		TotalTokens int `json:"totalTokens"`
	}
	if err := json.Unmarshal(respBody, &resp); err != nil || resp.TotalTokens == 0 {
		return estimateTokens(text), nil
	}
	return resp.TotalTokens, nil
}

func (p *OllamaProvider) CountTokens(ctx context.Context, text string) (int, error) {
	return estimateTokens(text), nil
}

func (p *ScriptProvider) CountTokens(ctx context.Context, text string) (int, error) {
	return estimateTokens(text), nil
}

func (p *ExternalScriptProvider) CountTokens(ctx context.Context, text string) (int, error) {
	return estimateTokens(text), nil
}
