package tools

import (
	"strings"
	"testing"

	"github.com/daybeam/vortex/config"
	"github.com/daybeam/vortex/core"
	"github.com/daybeam/vortex/core/obs"
	"github.com/daybeam/vortex/schemas"
)

// Regression for F9-D03: task-scoped admin subsystem actions were reachable
// without the ownership guard used by the HTTP and task-tool surfaces.
func TestAdminSubsystemActions_EnforceTaskOwnership(t *testing.T) {
	reg, err := config.NewRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	logger, err := obs.NewLogger(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { logger.Close() })
	engine := core.NewDirectedEngine(reg, nil, nil, nil, logger, nil, t.TempDir(), t.TempDir(), nil)
	t.Cleanup(engine.Stop)
	for _, graph := range []*schemas.TaskGraph{
		{TaskID: "alice-task", OwnerID: "alice", Status: schemas.GraphCompleted, Steps: map[string]*schemas.Step{"s1": {ID: "s1", Status: schemas.StepOK}}},
		{TaskID: "bob-task", OwnerID: "bob", Status: schemas.GraphCompleted, Steps: map[string]*schemas.Step{"s1": {ID: "s1", Status: schemas.StepOK}}},
		{TaskID: "legacy-task", Status: schemas.GraphCompleted, Steps: map[string]*schemas.Step{"s1": {ID: "s1", Status: schemas.StepOK}}},
	} {
		engine.RegisterGraphForTest(graph)
	}
	app := &App{Registry: reg, Scheduler: engine, Logger: logger, Tier: TierPublic, OwnerIsolation: true}
	registerAdminSubsystem(app)
	alice := ctxWithAuth(TierPublic, "alice")

	listed, err := registry.Invoke(alice, app, "admin", "list_tasks", nil)
	if err != nil {
		t.Fatal(err)
	}
	rows := listed.([]map[string]any)
	if len(rows) != 2 {
		t.Fatalf("alice list returned %d tasks, want alice + legacy: %+v", len(rows), rows)
	}
	ids := map[string]bool{}
	for _, row := range rows {
		ids[row["task_id"].(string)] = true
	}
	if !ids["alice-task"] || !ids["legacy-task"] || ids["bob-task"] {
		t.Fatalf("alice list leaked or omitted tasks: %+v", rows)
	}

	if _, err := registry.Invoke(alice, app, "admin", "get_step_result", map[string]any{"task_id": "bob-task", "step_id": "s1"}); err == nil || !strings.Contains(err.Error(), "task not found") {
		t.Fatalf("Tier1 cross-owner get_step_result error = %v, want task not found", err)
	}

	actions := []struct {
		action string
		args   map[string]any
	}{
		{action: "clear_task", args: map[string]any{"task_id": "bob-task"}},
		{action: "get_manifest", args: map[string]any{"task_id": "bob-task"}},
		{action: "get_step_result", args: map[string]any{"task_id": "bob-task", "step_id": "s1"}},
		{action: "patch_workspace", args: map[string]any{"task_id": "bob-task", "data": map[string]any{"forged": true}}},
		{action: "get_coordination_report", args: map[string]any{"task_id": "bob-task"}},
	}
	for _, tt := range actions {
		t.Run(tt.action, func(t *testing.T) {
			action := registry.Subsystems["admin"].Actions[tt.action]
			if _, err := action.Handler(alice, app, tt.args); err == nil || !strings.Contains(err.Error(), "task not found") {
				t.Fatalf("cross-owner %s error = %v, want task not found", tt.action, err)
			}
		})
	}
	if _, err := registry.Subsystems["admin"].Actions["get_manifest"].Handler(alice, app, map[string]any{"task_id": "alice-task"}); err != nil {
		t.Fatalf("owner positive control failed: %v", err)
	}
	if _, err := registry.Subsystems["admin"].Actions["get_manifest"].Handler(alice, app, map[string]any{"task_id": "legacy-task"}); err != nil {
		t.Fatalf("legacy positive control failed: %v", err)
	}
	admin := ctxWithAuth(TierAdmin, "alice")
	listed, err = registry.Invoke(admin, app, "admin", "list_tasks", nil)
	if err != nil || len(listed.([]map[string]any)) != 3 {
		t.Fatalf("admin positive control: list=%v err=%v", listed, err)
	}
}
