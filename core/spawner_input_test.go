package core

import (
	"context"
	"reflect"
	"testing"

	"github.com/daybeam/vortex/core/confirmation"
)

func TestCallWithMCPInput_RetriesWithInputResponses(t *testing.T) {
	calls := 0
	var seenExtra map[string]any
	doCall := func(extra map[string]any) (any, error) {
		calls++
		if calls == 1 {
			return map[string]any{
				"resultType": "input_required",
				"inputRequests": map[string]any{
					"login": map[string]any{
						"method": "elicitation/create",
						"params": map[string]any{
							"mode": "form",
							"requestedSchema": map[string]any{
								"type":       "object",
								"properties": map[string]any{"name": map[string]any{"type": "string"}},
							},
						},
					},
				},
				"requestState": "state-1",
			}, nil
		}
		seenExtra = extra
		return map[string]any{"resultType": "complete", "ok": true}, nil
	}
	s := &Spawner{InputHandler: func(
		_ context.Context, taskID, stepID, toolName, mcpID string,
		env *confirmation.MCPInputEnvelope,
	) (string, string, error) {
		if taskID != "task_1" || stepID != "s1" || toolName != "login" || mcpID != "mcp_1" {
			t.Fatalf("unexpected identity %s/%s/%s/%s", taskID, stepID, toolName, mcpID)
		}
		if env.Requests[0].Key != "login" {
			t.Fatalf("requests = %#v", env.Requests)
		}
		return "submit", `{"name":"octocat"}`, nil
	}}
	res, err := s.callWithMCPInput(context.Background(), "task_1", "s1", "login", "mcp_1", doCall)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("calls = %d, want 2", calls)
	}
	if seenExtra["requestState"] != "state-1" {
		t.Fatalf("requestState missing from retry: %#v", seenExtra)
	}
	responses, ok := seenExtra["inputResponses"].(map[string]any)
	if !ok {
		t.Fatalf("inputResponses missing: %#v", seenExtra)
	}
	want := map[string]any{
		"login": map[string]any{
			"action":  "accept",
			"content": map[string]any{"name": "octocat"},
		},
	}
	if !reflect.DeepEqual(responses, want) {
		t.Fatalf("responses = %#v, want %#v", responses, want)
	}
	if res.(map[string]any)["resultType"] != "complete" {
		t.Fatalf("final result = %#v", res)
	}
}

func TestCallWithMCPInput_NoHandlerFailsClosed(t *testing.T) {
	doCall := func(map[string]any) (any, error) {
		return map[string]any{
			"resultType": "input_required",
			"inputRequests": map[string]any{
				"x": map[string]any{"method": "elicitation/create", "params": map[string]any{}},
			},
		}, nil
	}
	s := &Spawner{}
	_, err := s.callWithMCPInput(context.Background(), "t", "s", "tool", "m", doCall)
	if err == nil {
		t.Fatal("expected fail-closed error without InputHandler")
	}
}

func TestCallWithMCPInput_CancelReturnsError(t *testing.T) {
	doCall := func(map[string]any) (any, error) {
		return map[string]any{
			"resultType": "input_required",
			"inputRequests": map[string]any{
				"x": map[string]any{"method": "elicitation/create", "params": map[string]any{
					"requestedSchema": map[string]any{"type": "object", "properties": map[string]any{}},
				}},
			},
		}, nil
	}
	s := &Spawner{InputHandler: func(context.Context, string, string, string, string, *confirmation.MCPInputEnvelope) (string, string, error) {
		return "cancel", "", nil
	}}
	_, err := s.callWithMCPInput(context.Background(), "t", "s", "tool", "m", doCall)
	if err == nil {
		t.Fatal("cancel must surface as an error")
	}
}
