package core

import (
	"fmt"

	"github.com/daybeam/vortex/providers"
	"github.com/daybeam/vortex/schemas"
)

// EmitEventFunc is the callback for emitting events from orchestrator steps
// to the originating chat session (or future input source). The sessionID
// identifies the destination; eventType/data/meta mirror ChatEvent fields.
//
// When nil, emit_event is a no-op. Injected by the API layer via
// Spawner.SetEmitEventFunc.
//
// See docs/completed/2026-11-30/CHAT_MODALITY_AND_ACTOR_DESIGN.md §5 (Phase 4).
type EmitEventFunc func(sessionID, eventType, data string, meta map[string]any) error

// EmitToolNames is the set of tools provided by the _emit virtual MCP.
var EmitToolNames = map[string]bool{
	"emit_event": true,
}

// emitEventToolDef is the tool definition for emit_event.
var emitEventToolDef = schemas.ToolDefinition{
	Name:        "emit_event",
	Description: "Emit an event to the chat session while the task is still running. Use this to send progress updates, intermediate results, or notifications to the user without waiting for the task to complete.",
	InputSchema: map[string]any{
		"type": "object",
		"properties": map[string]any{
			"event_type": map[string]any{
				"type":        "string",
				"description": "Event type. Use 'progress' for progress updates, 'speech' for voice output, 'action' for desktop actions, 'decision' for decisions requiring input, 'artifact' for file deliverables, or any custom type.",
			},
			"data": map[string]any{
				"type":        "string",
				"description": "Human-readable summary of the event.",
			},
			"meta": map[string]any{
				"type":        "object",
				"description": "Structured metadata. E.g. {current: 3, total: 10, phase: 'processing'} for progress events.",
			},
		},
		"required": []string{"event_type", "data"},
	},
}

// emitEventServerDef builds the _emit virtual MCP server definition.
func emitEventServerDef() providers.MCPServerDef {
	return providers.MCPServerDef{
		Name:  "_emit",
		URL:   "emit://internal",
		Tools: []schemas.ToolDefinition{emitEventToolDef},
	}
}

// handleEmitEventCall executes the emit_event tool. It extracts the
// sessionID from the SpawnRequest's ContextHub.Graph, then calls the
// OnEmitEvent callback. Returns (resultText, status).
func (s *Spawner) handleEmitEventCall(req *SpawnRequest, call providers.ToolCall) (string, string) {
	if s.OnEmitEvent == nil {
		return "emit_event is not available in this context", "error"
	}
	sessionID := ""
	if req.Hub != nil && req.Hub.Graph != nil {
		sessionID = req.Hub.Graph.SessionID
	}
	if sessionID == "" {
		return "emit_event requires a chat session context", "error"
	}
	eventType, _ := call.Arguments["event_type"].(string)
	if eventType == "" {
		return "event_type is required", "error"
	}
	data, _ := call.Arguments["data"].(string)
	meta, _ := call.Arguments["meta"].(map[string]any)
	if err := s.OnEmitEvent(sessionID, eventType, data, meta); err != nil {
		return fmt.Sprintf("emit_event failed: %v", err), "error"
	}
	return fmt.Sprintf("Event emitted (type=%s, session=%s)", eventType, sessionID), "success"
}
