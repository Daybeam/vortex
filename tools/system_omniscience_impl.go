package tools

import (
	"context"
	"fmt"
)

// SystemOmniscienceImpl implements core.SystemOmniscience via the existing
// subsystem Dispatch layer. All queries are read-only and reuse existing
// Tier1-whitelisted actions — no new subsystem actions are added.
// See docs/completed/2026-12-02/SYSTEM_OMNISCIENCE_BOUNDARY_PLAN.md §2.1.
type SystemOmniscienceImpl struct {
	App *App
}

func (i *SystemOmniscienceImpl) ListTasks(ctx context.Context, filter string, limit int) ([]map[string]any, error) {
	args := map[string]any{}
	if filter != "" {
		args["filter"] = filter
	}
	if limit > 0 {
		args["limit"] = limit
	}
	result, err := Dispatch(ctx, i.App, "admin", "list_tasks", args)
	if err != nil {
		return nil, fmt.Errorf("system.list_tasks: %w", err)
	}
	return normalizeList(result), nil
}

func (i *SystemOmniscienceImpl) ListSchedules(ctx context.Context) ([]map[string]any, error) {
	result, err := Dispatch(ctx, i.App, "schedule", "list", nil)
	if err != nil {
		return nil, fmt.Errorf("system.list_schedules: %w", err)
	}
	return normalizeList(result), nil
}

func (i *SystemOmniscienceImpl) ListRoles(ctx context.Context) ([]map[string]any, error) {
	result, err := Dispatch(ctx, i.App, "config", "list_roles", nil)
	if err != nil {
		return nil, fmt.Errorf("system.list_roles: %w", err)
	}
	return normalizeList(result), nil
}

func (i *SystemOmniscienceImpl) ListMCPs(ctx context.Context) ([]map[string]any, error) {
	result, err := Dispatch(ctx, i.App, "config", "list_mcps", nil)
	if err != nil {
		return nil, fmt.Errorf("system.list_mcps: %w", err)
	}
	return normalizeList(result), nil
}

func (i *SystemOmniscienceImpl) ListSkills(ctx context.Context) ([]map[string]any, error) {
	result, err := Dispatch(ctx, i.App, "config", "list_skills", nil)
	if err != nil {
		return nil, fmt.Errorf("system.list_skills: %w", err)
	}
	return normalizeList(result), nil
}

func (i *SystemOmniscienceImpl) InspectCapability(ctx context.Context, kind, id string) (map[string]any, error) {
	result, err := Dispatch(ctx, i.App, "capability", "inspect", map[string]any{
		"kind": kind,
		"id":   id,
	})
	if err != nil {
		return nil, fmt.Errorf("system.inspect_capability: %w", err)
	}
	m, ok := result.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("system.inspect_capability: unexpected result type %T", result)
	}
	return m, nil
}

func (i *SystemOmniscienceImpl) Health(ctx context.Context) (map[string]any, error) {
	result, err := Dispatch(ctx, i.App, "admin", "get_stats", nil)
	if err != nil {
		return nil, fmt.Errorf("system.health: %w", err)
	}
	m, ok := result.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("system.health: unexpected result type %T", result)
	}
	return m, nil
}

// normalizeList converts a Dispatch result to []map[string]any.
// Dispatch may return []any, []map[string]any, or a wrapper struct —
// this helper handles the common cases gracefully.
func normalizeList(result any) []map[string]any {
	if result == nil {
		return nil
	}
	switch v := result.(type) {
	case []map[string]any:
		return v
	case []any:
		out := make([]map[string]any, 0, len(v))
		for _, item := range v {
			if m, ok := item.(map[string]any); ok {
				out = append(out, m)
			}
		}
		return out
	case map[string]any:
		// Some subsystems wrap results in a map with a "data" key
		if data, ok := v["data"].([]any); ok {
			out := make([]map[string]any, 0, len(data))
			for _, item := range data {
				if m, ok := item.(map[string]any); ok {
					out = append(out, m)
				}
			}
			return out
		}
		return []map[string]any{v}
	}
	return nil
}
