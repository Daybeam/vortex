package core

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/daybeam/vortex/schemas"
)

// SystemOmniscience is the read-only window into system state. Implemented by
// the tools layer via Dispatch; injected into builtin meta-roles and the
// frontend harness. See docs/completed/2026-12-02/SYSTEM_OMNISCIENCE_BOUNDARY_PLAN.md §2.1.
type SystemOmniscience interface {
	ListTasks(ctx context.Context, filter string, limit int) ([]map[string]any, error)
	ListSchedules(ctx context.Context) ([]map[string]any, error)
	ListRoles(ctx context.Context) ([]map[string]any, error)
	ListMCPs(ctx context.Context) ([]map[string]any, error)
	ListSkills(ctx context.Context) ([]map[string]any, error)
	InspectCapability(ctx context.Context, kind, id string) (map[string]any, error)
	Health(ctx context.Context) (map[string]any, error)
}

// roleIsBuiltinMeta returns true for the three builtin meta-roles that
// receive the _system virtual MCP server. Identified by BaseCapability == "plan".
// See config/seed_builtins.go:142-185.
func roleIsBuiltinMeta(roleID string) bool {
	switch roleID {
	case "task_planner", "decision_arbiter", "sop_generator":
		return true
	}
	return false
}

// systemOmniscienceToolDefs returns the tool schemas for the _system virtual
// MCP server. These are read-only queries — no state mutation.
func systemOmniscienceToolDefs() []schemas.ToolDefinition {
	return []schemas.ToolDefinition{
		{
			Name:        "system.list_tasks",
			Description: "List running/queued/recent tasks. Optional filter: 'running', 'queued', 'recent'. Default limit 20.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"filter": map[string]any{"type": "string", "enum": []string{"running", "queued", "recent"}},
					"limit":  map[string]any{"type": "number", "description": "Max results (default 20)"},
				},
			},
		},
		{
			Name:        "system.list_schedules",
			Description: "List active schedules with next-run times.",
			InputSchema: map[string]any{"type": "object"},
		},
		{
			Name:        "system.list_roles",
			Description: "List role definitions with their capability and tool bindings.",
			InputSchema: map[string]any{"type": "object"},
		},
		{
			Name:        "system.list_mcps",
			Description: "List configured MCP servers with online/offline status and tool count.",
			InputSchema: map[string]any{"type": "object"},
		},
		{
			Name:        "system.list_skills",
			Description: "List skill definitions.",
			InputSchema: map[string]any{"type": "object"},
		},
		{
			Name:        "system.inspect_capability",
			Description: "Inspect a single role or skill's full definition.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"kind": map[string]any{"type": "string", "enum": []string{"role", "skill"}},
					"id":   map[string]any{"type": "string"},
				},
				"required": []string{"kind", "id"},
			},
		},
		{
			Name:        "system.health",
			Description: "Engine health summary: running tasks, memory, scheduler state.",
			InputSchema: map[string]any{"type": "object"},
		},
	}
}

// handleSystemToolCall routes a system.* tool call to the corresponding
// SystemOmniscience method and returns JSON-serialized result.
// Called from handleCoreToolCall when the tool name starts with "system.".
func (s *Spawner) handleSystemToolCall(ctx context.Context, call schemas.ToolCall) (string, error) {
	if s.systemOmniscience == nil {
		return "", fmt.Errorf("system tools not available (no omniscience wired)")
	}
	var result any
	var err error
	switch call.Name {
	case "system.list_tasks":
		filter, _ := call.Arguments["filter"].(string)
		limit := 20
		if l, ok := call.Arguments["limit"].(float64); ok && int(l) > 0 {
			limit = int(l)
		}
		result, err = s.systemOmniscience.ListTasks(ctx, filter, limit)
	case "system.list_schedules":
		result, err = s.systemOmniscience.ListSchedules(ctx)
	case "system.list_roles":
		result, err = s.systemOmniscience.ListRoles(ctx)
	case "system.list_mcps":
		result, err = s.systemOmniscience.ListMCPs(ctx)
	case "system.list_skills":
		result, err = s.systemOmniscience.ListSkills(ctx)
	case "system.inspect_capability":
		kind, _ := call.Arguments["kind"].(string)
		id, _ := call.Arguments["id"].(string)
		result, err = s.systemOmniscience.InspectCapability(ctx, kind, id)
	case "system.health":
		result, err = s.systemOmniscience.Health(ctx)
	default:
		return "", fmt.Errorf("unknown system tool: %s", call.Name)
	}
	if err != nil {
		return "", err
	}
	data, err := json.Marshal(result)
	if err != nil {
		return "", fmt.Errorf("system.%s: marshal failed: %w", call.Name, err)
	}
	return string(data), nil
}
