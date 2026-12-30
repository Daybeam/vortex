package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/daybeam/vortex/pkg/safelimits"
)

// SystemOneBatchItem is one independently-scored state.
//
// The batch endpoint exists because a System One model attends to `state`: asking
// several yes/no questions about ONE state cannot tell you which of several
// candidate strings is sensitive, it only tells you something about the whole
// string. Measured 2026-12-23 against laya-multilingual: "Ana Duarte" scored
// 0.88 not_sensitive as a state, while the same model given the full sentence had
// to average across everything in it. One item per candidate is the shape that
// matches what the model actually does.
type SystemOneBatchItem struct {
	State     string
	Questions map[string]any
}

// SystemOneBatchResult is one item's answers, keyed by question id.
type SystemOneBatchResult struct {
	Answers map[string]systemOneAnswer
	Usage   *systemOneUsage
}

// Batch posts every item in one forward pass and returns the answers in order.
//
// Wire note recorded because it cost time: `/v1/systemone/batch` answers with
// {"object":"list","data":[{model,answers,usage}, …]}, not with the single-item
// envelope. A mixed-up parse looks like "no answers" rather than an error.
func (p *SystemOneProvider) Batch(ctx context.Context, items []SystemOneBatchItem) ([]SystemOneBatchResult, error) {
	if p.cfg.BaseURL == "" {
		return nil, fmt.Errorf("systemone provider %q: base_url is required", p.name)
	}
	if len(items) == 0 {
		return nil, nil
	}
	body := make([]map[string]any, 0, len(items))
	for _, it := range items {
		body = append(body, map[string]any{
			"state":     it.State,
			"model":     p.cfg.Model,
			"questions": normalizeSystemOneQuestions(it.Questions),
		})
	}
	payload, err := json.Marshal(map[string]any{"items": body})
	if err != nil {
		return nil, fmt.Errorf("systemone provider %q: marshal batch: %w", p.name, err)
	}

	endpoint := strings.TrimRight(p.cfg.BaseURL, "/")
	if u, perr := url.Parse(endpoint); perr == nil && (u.Path == "" || u.Path == "/") {
		endpoint += "/v1/systemone/batch"
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("systemone provider %q: build batch request: %w", p.name, err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if p.cfg.APIKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+p.cfg.APIKey)
	}
	resp, err := p.client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("systemone provider %q: batch call: %w", p.name, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, safelimits.MaxErrorBody))
		return nil, fmt.Errorf("systemone provider %q: batch HTTP %d: %s", p.name, resp.StatusCode, string(raw))
	}

	var decoded struct {
		Data []struct {
			Answers map[string]systemOneAnswer `json:"answers"`
			Usage   *systemOneUsage            `json:"usage"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&decoded); err != nil {
		return nil, fmt.Errorf("systemone provider %q: decode batch: %w", p.name, err)
	}
	if len(decoded.Data) != len(items) {
		return nil, fmt.Errorf("systemone provider %q: batch returned %d results for %d items", p.name, len(decoded.Data), len(items))
	}
	out := make([]SystemOneBatchResult, len(decoded.Data))
	for i, d := range decoded.Data {
		out[i] = SystemOneBatchResult{Answers: d.Answers, Usage: d.Usage}
	}
	return out, nil
}

// ChoiceOf reads a choice answer as a string.
func ChoiceOf(res SystemOneBatchResult, questionID string) string {
	a, ok := res.Answers[questionID]
	if !ok {
		return ""
	}
	return a.Choice
}
