package confirmation

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/daybeam/vortex/schemas"
)

// MCPInputRequest is one elicitation request carried by an MRTR
// `input_required` tool result.
type MCPInputRequest struct {
	Key     string
	Method  string
	Mode    string
	Message string
	URL     string
	Schema  map[string]any
	Params  map[string]any
}

// MCPInputEnvelope is the normalized form of an MCP 2026-07-28
// InputRequiredResult. Multiple requests are flattened into one host form;
// BuildResponses groups the submitted values back into the wire map.
type MCPInputEnvelope struct {
	Requests     []MCPInputRequest
	RequestState string
	Unsupported  string
}

// ParseMCPInputRequired recognizes the MRTR result and returns a normalized
// envelope. ok=false means the result is an ordinary tool result.
func ParseMCPInputRequired(result any) (*MCPInputEnvelope, bool) {
	m, ok := result.(map[string]any)
	if !ok {
		return nil, false
	}
	resultType, _ := m["resultType"].(string)
	raw, hasRequests := m["inputRequests"].(map[string]any)
	if resultType != "input_required" && !hasRequests {
		return nil, false
	}
	env := &MCPInputEnvelope{RequestState: stringValue(m["requestState"])}
	keys := make([]string, 0, len(raw))
	for key := range raw {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		requestMap, _ := raw[key].(map[string]any)
		if requestMap == nil {
			continue
		}
		method := stringValue(requestMap["method"])
		if method == "" {
			method = "elicitation/create"
		}
		params, _ := requestMap["params"].(map[string]any)
		request := MCPInputRequest{
			Key:     key,
			Method:  method,
			Mode:    stringValue(params["mode"]),
			Message: stringValue(params["message"]),
			URL:     stringValue(params["url"]),
			Schema:  mapValue(params["requestedSchema"]),
			Params:  params,
		}
		if method != "elicitation/create" {
			if env.Unsupported == "" {
				env.Unsupported = fmt.Sprintf("%s (request %q)", method, key)
			}
			continue
		}
		env.Requests = append(env.Requests, request)
	}
	if len(env.Requests) == 0 && env.Unsupported == "" {
		env.Unsupported = "inputRequests contained no elicitation/create request"
	}
	return env, true
}

func (e *MCPInputEnvelope) HasForm() bool {
	if e == nil {
		return false
	}
	for _, request := range e.Requests {
		if request.Mode != "url" && len(request.Schema) > 0 {
			return true
		}
	}
	return false
}

func (e *MCPInputEnvelope) DecisionKind() schemas.DecisionKind {
	if e.HasForm() {
		return schemas.DecisionKindForm
	}
	return schemas.DecisionKindChoice
}

func (e *MCPInputEnvelope) Options() []string {
	if e.HasForm() {
		return []string{"submit", "cancel"}
	}
	return []string{"accept", "cancel"}
}

func (e *MCPInputEnvelope) Message() string {
	if e == nil {
		return ""
	}
	parts := make([]string, 0, len(e.Requests))
	for _, request := range e.Requests {
		text := strings.TrimSpace(request.Message)
		if request.Mode == "url" && request.URL != "" {
			if text != "" {
				text += " — "
			}
			text += request.URL
		}
		if text != "" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, "\n")
}

// DecisionSchema returns a flat JSON Schema for the host form. One request
// keeps its original schema; multiple requests are namespaced as key.field so
// StructuredInput can render them without nested-object support.
func (e *MCPInputEnvelope) DecisionSchema() map[string]any {
	form := make([]MCPInputRequest, 0, len(e.Requests))
	for _, request := range e.Requests {
		if request.Mode != "url" && len(request.Schema) > 0 {
			form = append(form, request)
		}
	}
	if len(form) == 0 {
		return nil
	}
	if len(form) == 1 {
		return form[0].Schema
	}
	props := map[string]any{}
	required := []string{}
	for _, request := range form {
		requestProps, _ := request.Schema["properties"].(map[string]any)
		requestRequired := stringSlice(request.Schema["required"])
		for name, schema := range requestProps {
			flat := request.Key + "." + name
			props[flat] = schema
			for _, req := range requestRequired {
				if req == name {
					required = append(required, flat)
					break
				}
			}
		}
	}
	out := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		sort.Strings(required)
		out["required"] = required
	}
	return out
}

// BuildResponses maps the host answer to the MCP `inputResponses` wire map.
func (e *MCPInputEnvelope) BuildResponses(choice, payload string) (map[string]any, error) {
	if e == nil {
		return nil, fmt.Errorf("empty input envelope")
	}
	if choice == "cancel" {
		return nil, fmt.Errorf("input required cancelled")
	}
	if choice != "submit" && choice != "accept" {
		return nil, fmt.Errorf("unsupported input choice %q", choice)
	}

	var values map[string]any
	if strings.TrimSpace(payload) != "" {
		if err := json.Unmarshal([]byte(payload), &values); err != nil {
			return nil, fmt.Errorf("invalid input payload: %w", err)
		}
	}
	if values == nil {
		values = map[string]any{}
	}

	out := make(map[string]any, len(e.Requests))
	formCount := 0
	for _, request := range e.Requests {
		if request.Mode != "url" && len(request.Schema) > 0 {
			formCount++
		}
	}
	for _, request := range e.Requests {
		response := map[string]any{"action": "accept"}
		if request.Mode != "url" && len(request.Schema) > 0 {
			content := map[string]any{}
			if formCount == 1 {
				for k, v := range values {
					content[k] = v
				}
			} else {
				prefix := request.Key + "."
				for k, v := range values {
					if strings.HasPrefix(k, prefix) {
						content[strings.TrimPrefix(k, prefix)] = v
					}
				}
			}
			response["content"] = content
		}
		out[request.Key] = response
	}
	return out, nil
}

func stringValue(v any) string {
	s, _ := v.(string)
	return s
}

func mapValue(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func stringSlice(v any) []string {
	raw, _ := v.([]any)
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}
