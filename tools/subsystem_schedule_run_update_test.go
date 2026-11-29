package tools

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/daybeam/vortex/core"
	"github.com/daybeam/vortex/core/obs"
	"github.com/daybeam/vortex/schemas"
	"github.com/daybeam/vortex/store"
)

// runUpdateStubScheduler is the smallest OrchestrationEngine that lets
// ScheduleManager.RunNowForOwner complete without a real engine.
type runUpdateStubScheduler struct{}

func (runUpdateStubScheduler) Submit(_ []schemas.StepInput) (string, error) { return "task-run", nil }
func (runUpdateStubScheduler) GetStatus(_ string, _ ...string) (map[string]any, bool) {
	return nil, false
}
func (runUpdateStubScheduler) WaitTask(_ context.Context, _ string, _ time.Duration, _ ...string) (map[string]any, bool) {
	return map[string]any{"status": string(schemas.GraphCompleted)}, true
}
func (runUpdateStubScheduler) SubmitDecision(_, _, _ string) error { return nil }
func (runUpdateStubScheduler) SubmitDecisionWithPayload(_, _, _, _ string) error {
	return nil
}
func (runUpdateStubScheduler) Clear(_ string) error                        { return nil }
func (runUpdateStubScheduler) GetStepResult(_, _ string) *store.StepResult { return nil }
func (runUpdateStubScheduler) GetManifest(_ string) (map[string]any, bool) { return nil, false }
func (runUpdateStubScheduler) CancelTask(_ string) error                   { return nil }
func (runUpdateStubScheduler) PatchWorkspace(_ string, _ map[string]any) error {
	return nil
}
func (runUpdateStubScheduler) Refresh() error { return nil }

func newRunUpdateTestApp(t *testing.T) (*App, context.Context, context.Context) {
	t.Helper()
	logger, err := obs.NewLogger(filepath.Join(t.TempDir(), "logs"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(logger.Close)

	ss := store.NewScheduleStore(filepath.Join(t.TempDir(), "schedules.json"), nil)
	sched := &schemas.Schedule{
		ID: "alice-sched", Name: "original", OwnerID: "alice",
		Type: schemas.ScheduleInterval, Interval: "1h", Status: schemas.ScheduleActive,
		RunCount: 3, CreatedAt: time.Now().Add(-time.Hour),
		NextRun:    time.Now().Add(time.Hour),
		Deliver:    schemas.DeliverTarget{Mode: "", OnMissing: "inbox"},
		TaskInputs: []schemas.StepInput{{Task: "work"}},
	}
	if err := ss.Set(sched); err != nil {
		t.Fatal(err)
	}
	sm := core.NewScheduleManager(runUpdateStubScheduler{}, nil, ss, logger)
	t.Cleanup(sm.Stop)

	app := &App{Tier: TierPublic, OwnerIsolation: true, SStore: ss, Schedule: sm}
	registerScheduleSubsystem(app)
	alice := context.WithValue(context.Background(), AuthTierKey, TierPublic)
	alice = context.WithValue(alice, AuthOwnerKey, "alice")
	bob := context.WithValue(context.Background(), AuthTierKey, TierPublic)
	bob = context.WithValue(bob, AuthOwnerKey, "bob")
	return app, alice, bob
}

func TestScheduleActions_RunOwnerScoped(t *testing.T) {
	app, alice, bob := newRunUpdateTestApp(t)

	out, err := registry.Invoke(alice, app, "schedule", "run", map[string]any{"id": "alice-sched"})
	if err != nil {
		t.Fatal(err)
	}
	result, ok := out.(map[string]any)
	if !ok || result["task_id"] != "task-run" {
		t.Fatalf("run result = %+v (%T)", out, out)
	}

	if _, err := registry.Invoke(bob, app, "schedule", "run", map[string]any{"id": "alice-sched"}); err == nil {
		t.Fatal("cross-owner run must be denied")
	}
	if _, err := registry.Invoke(alice, app, "schedule", "run", map[string]any{}); err == nil {
		t.Fatal("run without id must fail")
	}
}

func TestScheduleActions_UpdatePreservesOwnerAndRuntimeState(t *testing.T) {
	app, alice, bob := newRunUpdateTestApp(t)

	before := app.SStore.Get("alice-sched")
	createdAt, status := before.CreatedAt, before.Status
	runCount, nextRun := before.RunCount, before.NextRun

	args := map[string]any{
		"id":                 "alice-sched",
		"name":               "renamed",
		"type":               "interval",
		"interval":           "2h",
		"owner_id":           "bob", // attempt to reassign
		"submitter_is_admin": true,  // attempt to escalate
		"task_inputs":        []any{map[string]any{"task": "edited", "submitter_is_admin": true}},
		"deliver":            map[string]any{"mode": "", "on_missing": "inbox"},
	}
	if _, err := registry.Invoke(alice, app, "schedule", "update", args); err != nil {
		t.Fatal(err)
	}

	got := app.SStore.Get("alice-sched")
	if got.Name != "renamed" || got.Interval != "2h" {
		t.Fatalf("update not applied: %+v", got)
	}
	if got.OwnerID != "alice" || got.SubmitterIsAdmin {
		t.Fatalf("owner/tier escalated: %+v", got)
	}
	if len(got.TaskInputs) != 1 || got.TaskInputs[0].Task != "edited" || got.TaskInputs[0].SubmitterIsAdmin {
		t.Fatalf("task_inputs not sanitized: %+v", got.TaskInputs)
	}
	if got.RunCount != runCount || !got.CreatedAt.Equal(createdAt) || got.Status != status || !got.NextRun.Equal(nextRun) {
		t.Fatalf("runtime state overwritten: %+v", got)
	}

	// Cross-owner update is denied and leaves the row untouched.
	args["name"] = "stolen"
	if _, err := registry.Invoke(bob, app, "schedule", "update", args); err == nil {
		t.Fatal("cross-owner update must be denied")
	}
	if after := app.SStore.Get("alice-sched"); after.Name != "renamed" {
		t.Fatalf("cross-owner update changed the row: %+v", after)
	}

	// Invalid type / deliver are rejected before any write.
	args["type"] = "bogus"
	if _, err := registry.Invoke(alice, app, "schedule", "update", args); err == nil {
		t.Fatal("invalid type must fail")
	}
	args["type"] = "interval"
	args["deliver"] = map[string]any{"mode": "webhook", "on_missing": "nope"}
	if _, err := registry.Invoke(alice, app, "schedule", "update", args); err == nil {
		t.Fatal("invalid deliver must fail")
	}
}
