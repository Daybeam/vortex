package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/daybeam/vortex/providers"
	"github.com/daybeam/vortex/schemas"
)

func registerScheduleSubsystem(app *App) {
	s := &Subsystem{
		Name:        "schedule",
		Description: "Task scheduling and automation.",
		Actions:     make(map[string]Action),
	}

	s.Actions["list"] = Action{
		Name:        "list",
		Description: "List all schedules.",
		Handler: func(ctx context.Context, app *App, args map[string]any) (any, error) {
			return app.SStore.ListVisible(CallerOwnerID(ctx), ResourceScopeIsUnrestricted(ctx, app)), nil
		},
	}

	// Read-only, owner-scoped run history. Same response shape as
	// GET /api/schedules/history — the bridge delegates that route here.
	s.Actions["history"] = Action{
		Name:        "history",
		Description: "List schedule run history (owner-scoped).",
		Parameters: map[string]any{
			"schedule_id": "string (optional) - only runs of this schedule; invisible schedules return not found",
			"trigger":     "string (optional) - schedule_triggered | schedule_manual_trigger",
			"status":      "string (optional) - running | completed | failed | submit_failed | cancelled | timeout",
			"from":        "string (optional) - RFC3339 lower bound on started_at",
			"to":          "string (optional) - RFC3339 upper bound on started_at",
			"limit":       "int (optional, default 50, max 200)",
			"offset":      "int (optional, default 0)",
		},
		Handler: func(ctx context.Context, app *App, args map[string]any) (any, error) {
			filter, err := ParseScheduleHistoryArgs(args)
			if err != nil {
				return nil, err
			}
			return QueryScheduleHistory(ctx, app, filter)
		},
	}

	// Manual trigger, mirroring POST /api/schedules/run. RunNowForOwner does the
	// visibility check itself, so a hidden schedule fails like a missing one.
	s.Actions["run"] = Action{
		Name:        "run",
		Description: "Run a schedule immediately (owner-scoped).",
		Parameters:  map[string]any{"id": "string (required) - schedule id"},
		Handler: func(ctx context.Context, app *App, args map[string]any) (any, error) {
			id := strArg(args, "id")
			if id == "" {
				return nil, fmt.Errorf("schedule id is required")
			}
			if app.Schedule == nil {
				return nil, fmt.Errorf("schedule manager not available")
			}
			taskID, err := app.Schedule.RunNowForOwner(id, CallerOwnerID(ctx), ResourceScopeIsUnrestricted(ctx, app))
			if err != nil {
				return nil, err
			}
			return map[string]any{"task_id": taskID}, nil
		},
	}

	s.Actions["create"] = Action{
		Name:        "create",
		Description: "Create a new schedule for a task.",
		Parameters: map[string]any{
			"name":        "string (required)",
			"type":        "string (required) - once|interval|cron",
			"run_at":      "string (optional) - ISO8601 for 'once'",
			"interval":    "string (optional) - duration like '1h', '30m' for 'interval'",
			"cron_expr":   "string (optional) - cron expression for 'cron'",
			"task_inputs": "[]object (required) - step definitions",
			"max_runs":    "int (optional)",
			"on_failure":  "string (optional) - ignore|retry_next_window|alert",
			"deliver":     "object (optional) - mode=session_current|webhook, session_id, webhook_url, on_missing=inbox|webhook",
		},
		Handler: func(ctx context.Context, app *App, args map[string]any) (any, error) {
			data, err := json.Marshal(args)
			if err != nil {
				return nil, err
			}
			var req struct {
				Name       string                  `json:"name"`
				Type       schemas.ScheduleType    `json:"type"`
				RunAt      *time.Time              `json:"run_at"`
				Interval   string                  `json:"interval"`
				CronExpr   string                  `json:"cron_expr"`
				TaskInputs []schemas.StepInput     `json:"task_inputs"`
				MaxRuns    int                     `json:"max_runs"`
				OnFailure  schemas.OnFailurePolicy `json:"on_failure"`
				Deliver    schemas.DeliverTarget   `json:"deliver"`
			}
			if err := json.Unmarshal(data, &req); err != nil {
				return nil, err
			}

			if req.Name == "" || req.Type == "" || len(req.TaskInputs) == 0 {
				return nil, fmt.Errorf("missing name, type, or task_inputs")
			}
			if err := schemas.ValidateDeliverTarget(req.Deliver); err != nil {
				return nil, err
			}
			if req.Deliver.Mode == "session_current" && req.Deliver.OnMissing == "" {
				req.Deliver.OnMissing = "inbox"
			}

			owner, err := RequireResourceOwner(ctx, app)
			if err != nil {
				return nil, err
			}
			sch := &schemas.Schedule{
				ID:               fmt.Sprintf("sch_%s", uuid.New().String()[:6]),
				Name:             req.Name,
				Type:             req.Type,
				RunAt:            req.RunAt,
				Interval:         req.Interval,
				CronExpr:         req.CronExpr,
				TaskInputs:       req.TaskInputs,
				Status:           schemas.ScheduleActive,
				MaxRuns:          req.MaxRuns,
				OnFailure:        req.OnFailure,
				Deliver:          req.Deliver,
				OwnerID:          owner,
				SubmitterIsAdmin: EffectiveTier(ctx, app) == TierAdmin,
				CreatedAt:        time.Now(),
			}

			// Initial NextRun is left for ScheduleManager.scan to settle. The
			// manager's own method is unreachable here (App -> ScheduleManager ->
			// Scheduler -> App), which is why core exposes the pure
			// ScheduleNextRunAfter instead — resume below uses it. Setting NextRun
			// to Now for a new row is deliberate: it fires on the next scan.
			sch.NextRun = time.Now()
			if sch.Type == schemas.ScheduleOnce && sch.RunAt != nil {
				sch.NextRun = *sch.RunAt
			}

			if err := app.SStore.Set(sch); err != nil {
				return nil, err
			}
			return map[string]any{"ok": true, "schedule_id": sch.ID}, nil
		},
	}

	// Equivalent of POST /api/schedules/update without importing pkg/api.
	// Starts from the visible row, so owner/submitter tier and runtime state
	// survive an edit even if the caller sends forged values for them.
	s.Actions["update"] = Action{
		Name:        "update",
		Description: "Update a schedule (owner-scoped; owner, tier and runtime state are preserved).",
		Parameters: map[string]any{
			"id":          "string (required) - schedule id",
			"name":        "string",
			"type":        "string - once|interval|cron",
			"run_at":      "string (optional) - ISO8601 for 'once'",
			"interval":    "string (optional) - duration like '1h'",
			"cron_expr":   "string (optional) - cron expression",
			"task_inputs": "[]object (optional) - step definitions",
			"max_runs":    "int (optional)",
			"on_failure":  "string (optional) - ignore|retry_next_window|alert",
			"deliver":     "object (optional) - mode=session_current|webhook",
		},
		Handler: func(ctx context.Context, app *App, args map[string]any) (any, error) {
			data, err := json.Marshal(args)
			if err != nil {
				return nil, err
			}
			var req schemas.Schedule
			if err := json.Unmarshal(data, &req); err != nil {
				return nil, err
			}
			if req.ID == "" {
				return nil, fmt.Errorf("schedule id is required")
			}
			existing := GetVisibleSchedule(ctx, app, req.ID)
			if existing == nil {
				return nil, fmt.Errorf("not found")
			}
			if _, err := RequireResourceOwner(ctx, app); err != nil {
				return nil, err
			}
			if req.Type != "" {
				switch req.Type {
				case schemas.ScheduleOnce, schemas.ScheduleInterval, schemas.ScheduleCron:
				default:
					return nil, fmt.Errorf("invalid schedule type %q", req.Type)
				}
			}
			if err := schemas.ValidateDeliverTarget(req.Deliver); err != nil {
				return nil, err
			}
			if req.Deliver.Mode == "session_current" && req.Deliver.OnMissing == "" {
				req.Deliver.OnMissing = "inbox"
			}

			createdAt, status, runCount := existing.CreatedAt, existing.Status, existing.RunCount
			lastRun, nextRun := existing.LastRun, existing.NextRun
			ownerID, submitterIsAdmin := existing.OwnerID, existing.SubmitterIsAdmin

			existing.Name = req.Name
			existing.Type = req.Type
			existing.RunAt = req.RunAt
			existing.Interval = req.Interval
			existing.CronExpr = req.CronExpr
			if len(req.TaskInputs) > 0 {
				existing.TaskInputs = req.TaskInputs
				// Same policy submitAndTrack applies at trigger time: an ordinary
				// owner cannot smuggle admin tier in through task_inputs.
				for i := range existing.TaskInputs {
					existing.TaskInputs[i].SubmitterIsAdmin = ownerID == "" || submitterIsAdmin
				}
			}
			existing.OnFailure = req.OnFailure
			existing.MaxRuns = req.MaxRuns
			existing.Deliver = req.Deliver

			existing.CreatedAt, existing.Status, existing.RunCount = createdAt, status, runCount
			existing.LastRun, existing.NextRun = lastRun, nextRun
			existing.OwnerID, existing.SubmitterIsAdmin = ownerID, submitterIsAdmin

			if err := app.SStore.Set(existing); err != nil {
				return nil, err
			}
			return map[string]any{"ok": true}, nil
		},
	}

	s.Actions["pause"] = Action{
		Name:        "pause",
		Description: "Pause a schedule.",
		Parameters:  map[string]any{"schedule_id": "string"},
		Handler: func(ctx context.Context, app *App, args map[string]any) (any, error) {
			id := strArg(args, "schedule_id")
			sch := GetVisibleSchedule(ctx, app, id)
			if sch == nil {
				return nil, fmt.Errorf("not found")
			}
			sch.Status = schemas.SchedulePaused
			if err := app.SStore.Set(sch); err != nil {
				return nil, err
			}
			return map[string]any{"ok": true}, nil
		},
	}

	// audit O5, decision Q4-1 (2026-11-05): pause existed on MCP, resume did
	// not, and a bare status flip would fire the catch-up run the pause was
	// meant to prevent. Resume skips; reasoning in subsystem_schedule_resume.go.
	s.Actions["resume"] = resumeAction()

	s.Actions["delete"] = Action{
		Name:        "delete",
		Description: "Delete a schedule.",
		Parameters:  map[string]any{"schedule_id": "string"},
		Handler: func(ctx context.Context, app *App, args map[string]any) (any, error) {
			id := strArg(args, "schedule_id")
			if GetVisibleSchedule(ctx, app, id) == nil {
				return nil, fmt.Errorf("not found")
			}
			if err := app.SStore.Delete(id); err != nil {
				return nil, err
			}
			return map[string]any{"ok": true}, nil
		},
	}

	// audit O6, decision Q4-2 (2026-11-04): this body clears provider caches and
	// reloads the tool registry — it has never touched SStore, so a caller who
	// edited schedules.json and invoked it got a green "ok" and stale cron rows.
	// Renamed to what it does. The alternative, calling ScheduleStore.Reload here,
	// was rejected on two measured grounds: Reload is merge-only (store/schedule.go:36
	// requires len(list) > 0 and never clears the map, so deleted rows resurrect) and
	// it holds ScheduleStore.Mu across up to 10s of backend I/O while the 30s scan
	// ticker fires the same *schemas.Schedule pointers.
	s.Actions["reload_registry"] = Action{
		Name:        "reload_registry",
		Description: "Clear provider caches and reload the tool registry from disk. Does NOT reload the schedule store — the previous name \"reload\" implied that it did.",
		Handler: func(ctx context.Context, app *App, args map[string]any) (any, error) {
			providers.ClearCache()
			if err := app.Registry.Load(); err != nil {
				return nil, fmt.Errorf("failed to reload registry: %w", err)
			}
			return map[string]any{"ok": true}, nil
		},
	}

	// Tombstone: the old name must not degrade into "action not found", which
	// reads as a typo, and must not keep answering ok while doing the wrong
	// thing. Invoke checks the tier before running a handler, so this message
	// reaches admins only.
	s.Actions["reload"] = Action{
		Name:        "reload",
		Description: "Removed — renamed to `reload_registry` (register O6). This action never reloaded the schedule store.",
		Handler: func(ctx context.Context, app *App, args map[string]any) (any, error) {
			return nil, fmt.Errorf(`schedule.reload was renamed to schedule.reload_registry: it clears provider caches and reloads the tool registry, and has never reloaded the schedule store (register O6). Use "reload_registry" for that behavior, or "config.reload" for the same body`)
		},
	}

	registry.Register(s)
}
