package tools

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/daybeam/vortex/config"
	"github.com/daybeam/vortex/core"
)

func registerAdminSubsystem(app *App) {
	s := &Subsystem{
		Name:        "admin",
		Description: "Logs, stats, and task management.",
		Actions:     make(map[string]Action),
	}

	s.Actions["list_tasks"] = Action{
		Name:        "list_tasks",
		Description: "List task graphs.",
		Handler: func(ctx context.Context, app *App, args map[string]any) (any, error) {
			graphs := app.Scheduler.ListGraphs()
			visible := make([]map[string]any, 0, len(graphs))
			for _, graph := range graphs {
				taskID, _ := graph["task_id"].(string)
				if CheckTaskOwnership(ctx, app.Scheduler.GetTaskOwner(taskID)) {
					visible = append(visible, graph)
				}
			}
			return visible, nil
		},
	}

	s.Actions["clear_task"] = Action{
		Name:        "clear_task",
		Description: "Clear a completed task.",
		Parameters:  map[string]any{"task_id": "string"},
		Handler: func(ctx context.Context, app *App, args map[string]any) (any, error) {
			id := strArg(args, "task_id")
			if DenyIfNotOwner(ctx, app, id) {
				return nil, fmt.Errorf("task not found")
			}
			return map[string]any{"ok": true}, app.Scheduler.Clear(id)
		},
	}

	s.Actions["get_stats"] = Action{
		Name:        "get_stats",
		Description: "Get usage statistics.",
		Handler: func(ctx context.Context, app *App, args map[string]any) (any, error) {
			return core.GetGlobalStats().GetSnapshot(), nil
		},
	}

	s.Actions["get_manifest"] = Action{
		Name:        "get_manifest",
		Description: "Get full task manifest.",
		Parameters:  map[string]any{"task_id": "string"},
		Handler: func(ctx context.Context, app *App, args map[string]any) (any, error) {
			id := strArg(args, "task_id")
			if DenyIfNotOwner(ctx, app, id) {
				return nil, fmt.Errorf("task not found")
			}
			manifest, ok := app.Scheduler.GetManifest(id)
			if !ok {
				return nil, fmt.Errorf("not found")
			}
			return manifest, nil
		},
	}

	s.Actions["get_step_result"] = Action{
		Name:        "get_step_result",
		Description: "Get result of a specific task step.",
		Parameters:  map[string]any{"task_id": "string", "step_id": "string"},
		Handler: func(ctx context.Context, app *App, args map[string]any) (any, error) {
			tid := strArg(args, "task_id")
			sid := strArg(args, "step_id")
			if DenyIfNotOwner(ctx, app, tid) {
				return nil, fmt.Errorf("task not found")
			}
			res := app.Scheduler.GetStepResult(tid, sid)
			if res == nil {
				return nil, fmt.Errorf("not found")
			}
			return res, nil
		},
	}

	s.Actions["patch_workspace"] = Action{
		Name:        "patch_workspace",
		Description: "Inject or modify structured data in a task's GlobalWorkspace (EvoX). Allows external correction of data flow.",
		Parameters: map[string]any{
			"task_id": "string (required)",
			"data":    "object (required) - Key-value pairs to merge into workspace",
		},
		Handler: func(ctx context.Context, app *App, args map[string]any) (any, error) {
			tid := strArg(args, "task_id")
			data, ok := args["data"].(map[string]any)
			if !ok {
				return nil, fmt.Errorf("'data' must be an object")
			}
			if tid == "" {
				return nil, fmt.Errorf("'task_id' is required")
			}
			if DenyIfNotOwner(ctx, app, tid) {
				return nil, fmt.Errorf("task not found")
			}
			return map[string]any{"ok": true}, app.Scheduler.PatchWorkspace(tid, data)
		},
	}

	s.Actions["get_coordination_report"] = Action{
		Name:        "get_coordination_report",
		Description: "Calculate coordination metrics (arXiv:2608.16801) for a task graph: network density, centrality, and S/M token ratio.",
		Parameters: map[string]any{
			"task_id": "string (required)",
		},
		Handler: func(ctx context.Context, app *App, args map[string]any) (any, error) {
			tid := strArg(args, "task_id")
			if DenyIfNotOwner(ctx, app, tid) {
				return nil, fmt.Errorf("task not found")
			}
			manifest, ok := app.Scheduler.GetManifest(tid)
			if !ok {
				return nil, fmt.Errorf("task %s not found", tid)
			}

			// In a real implementation, we'd deserialize to TaskGraph to access CoordinationEdges.
			// Since GetManifest returns map[string]any, we look for coordination_edges key.
			edgesRaw, ok := manifest["coordination_edges"].([]any)
			if !ok || len(edgesRaw) == 0 {
				return map[string]any{"status": "no_data", "message": "No coordination edges recorded for this task."}, nil
			}

			totalPayload := int64(0)
			sharedPayload := int64(0)
			messagePayload := int64(0)
			nodeMap := make(map[string]bool)

			for _, e := range edgesRaw {
				// audit CRIT-4 (2026-10-08): use comma-ok checks instead of unchecked
				// type assertions — panics on malformed coordination-edge data.
				edge, ok := e.(map[string]any)
				if !ok {
					continue
				}
				payloadF, ok := edge["payload"].(float64)
				if !ok {
					continue
				}
				payload := int64(payloadF)
				totalPayload += payload
				if edge["type"] == "shared_vfs" {
					sharedPayload += payload
				} else {
					messagePayload += payload
				}
				src, ok := edge["source"].(string)
				if !ok {
					continue
				}
				tgt, ok := edge["target"].(string)
				if !ok {
					continue
				}
				nodeMap[src] = true
				nodeMap[tgt] = true
			}

			numNodes := len(nodeMap)
			numEdges := len(edgesRaw)
			density := 0.0
			if numNodes > 1 {
				density = float64(numEdges) / float64(numNodes*(numNodes-1))
			}

			return map[string]any{
				"task_id":          tid,
				"network_density":  fmt.Sprintf("%.4f", density),
				"node_count":       numNodes,
				"edge_count":       numEdges,
				"total_data_load":  totalPayload,
				"sm_ratio":         fmt.Sprintf("%.2f", float64(sharedPayload)/float64(messagePayload+1)), // Avoid div by zero
				"shared_data_pct":  fmt.Sprintf("%.1f%%", float64(sharedPayload)/float64(totalPayload+1)*100),
				"message_data_pct": fmt.Sprintf("%.1f%%", float64(messagePayload)/float64(totalPayload+1)*100),
			}, nil
		},
	}

	s.Actions["import_skills"] = Action{
		Name:        "import_skills",
		Description: "Import external agentskills.io-compliant SKILL.md bundles into the Orchestrator registry. Scans a directory recursively for SKILL.md files and registers them as native Skills (and SOPs if multi-step).",
		Parameters: map[string]any{
			"skill_directory": "string (required) - Absolute path to root directory containing SKILL.md files",
		},
		Handler: func(ctx context.Context, app *App, args map[string]any) (any, error) {
			skillDir := strArg(args, "skill_directory")
			if skillDir == "" {
				return nil, fmt.Errorf("skill_directory is required")
			}
			adapter := core.NewExternalSkillAdapter(app.Registry)
			count, err := adapter.ImportSkillDirectory(skillDir)
			if err != nil {
				return nil, fmt.Errorf("import failed: %w", err)
			}
			return map[string]any{
				"imported_count": count,
				"directory":      skillDir,
			}, nil
		},
	}

	s.Actions["sync_skills"] = Action{
		Name:        "sync_skills",
		Description: "Sync skills from a GitHub repository. Downloads the repo tarball (preserving directory structure including scripts/assets/references) and imports using the same parser as import_skills.",
		Parameters: map[string]any{
			"owner": "string (required) - GitHub repo owner (e.g. mattpocock)",
			"repo":  "string (required) - GitHub repo name (e.g. skills)",
			"path":  "string (optional) - Path within repo to sync from (default: root)",
		},
		Handler: func(ctx context.Context, app *App, args map[string]any) (any, error) {
			owner := strArg(args, "owner")
			repo := strArg(args, "repo")
			repoPath := strArg(args, "path")
			if owner == "" || repo == "" {
				return nil, fmt.Errorf("owner and repo are required")
			}

			ctx, cancel := context.WithTimeout(ctx, 120*time.Second)
			defer cancel()

			// Persistent cache directory — NOT a tempDir. This fixes Gap 3.2
			// (SkillDir dangling): ImportSkillDirectory sets SkillDir to a path
			// inside this directory, and it must survive the handler's return
			// so that promoted skills can read SKILL.md via readSkillBody.
			// PendingSkillGC cleans up expired entries (including os.RemoveAll
			// on SkillDir) after the staging TTL.
			cacheDir := filepath.Join(app.RootDir, "skills-cache", owner+"-"+repo)
			if app.RootDir == "" {
				cacheDir = filepath.Join(os.TempDir(), "orch-skills-cache", owner+"-"+repo)
			}

			if err := app.ResourceLoader.FetchArchive(ctx, owner, repo, cacheDir); err != nil {
				return nil, fmt.Errorf("failed to download archive from %s/%s: %w", owner, repo, err)
			}

			importDir := cacheDir
			if repoPath != "" {
				importDir = filepath.Join(cacheDir, repoPath)
			}

			adapter := core.NewExternalSkillAdapter(app.Registry)
			imported, err := adapter.ImportSkillDirectory(importDir)
			if err != nil {
				return nil, fmt.Errorf("import failed: %w", err)
			}

			return map[string]any{
				"imported_count": imported,
				"source":         fmt.Sprintf("%s/%s/%s", owner, repo, repoPath),
				"cache_dir":      cacheDir,
			}, nil
		},
	}

	s.Actions["promote_skill"] = Action{
		Name:        "promote_skill",
		Description: "Promote a pending external skill to the active registry, making it discoverable and injectable. Use after testing an imported skill to confirm it is trustworthy.",
		Parameters: map[string]any{
			"skill_id": "string (required) - ID of the pending skill to promote",
			"replace":  "bool (optional) - overwrite an existing active skill with the same ID but a different content digest (default false: refuse and report the conflict)",
		},
		Handler: func(ctx context.Context, app *App, args map[string]any) (any, error) {
			skillID := strArg(args, "skill_id")
			if skillID == "" {
				return nil, fmt.Errorf("skill_id is required")
			}
			replace := boolArg(args, "replace")

			app.Registry.Mu.Lock()
			skill, ok := app.Registry.PendingSkills[skillID]
			if !ok {
				app.Registry.Mu.Unlock()
				return nil, fmt.Errorf("pending skill %q not found", skillID)
			}
			if app.Registry.Skills == nil {
				app.Registry.Skills = make(map[string]*config.Skill)
			}
			// G1 (docs/plan/SKILL_PROVENANCE_AND_SEP2640.md P2): promotion used
			// to be a blind map write. Approval binds content, not the name:
			// same digest = idempotent renew; different digest = refuse unless
			// the caller explicitly passes replace=true.
			outcome := "promoted"
			var collisionDetail map[string]any
			if existing, exists := app.Registry.Skills[skillID]; exists && existing != nil {
				oldDigest := core.SkillDigest(existing)
				newDigest := core.SkillDigest(skill)
				switch {
				case oldDigest == newDigest:
					outcome = "renewed"
				case replace:
					outcome = "replaced"
					collisionDetail = map[string]any{
						"skill_id":        skillID,
						"existing_digest": oldDigest,
						"pending_digest":  newDigest,
						"existing_source": string(existing.Source),
						"action":          "replaced by explicit replace=true",
					}
				default:
					app.Registry.Mu.Unlock()
					if app.Logger != nil {
						app.Logger.Log(core.EventSkillIDCollision, skillID, "", map[string]any{
							"skill_id":            skillID,
							"existing_digest":     oldDigest,
							"pending_digest":      newDigest,
							"existing_source":     string(existing.Source),
							"existing_capability": existing.Capability,
							"action":              "promote refused; pass replace=true to overwrite",
						})
					}
					return nil, fmt.Errorf("skill %q is already active with different content (existing: capability=%q source=%q digest=%s; pending: digest=%s); pass replace=true to overwrite or promote under a new ID",
						skillID, existing.Capability, existing.Source, oldDigest, newDigest)
				}
			}
			// P3 (docs/plan/SKILL_PROVENANCE_AND_SEP2640.md): record what was
			// approved — the syncer compares incoming digests against this and
			// demotes the skill back to staging when the content changes.
			// Also pins ContentDigest for skills staged before P1 stamped it.
			digest := core.SkillDigest(skill)
			skill.ContentDigest = digest
			skill.ApprovedDigest = digest
			app.Registry.Skills[skillID] = skill
			delete(app.Registry.PendingSkills, skillID)
			app.Registry.Mu.Unlock()

			if collisionDetail != nil && app.Logger != nil {
				app.Logger.Log(core.EventSkillIDCollision, skillID, "", collisionDetail)
			}

			// Rebuild capability index so the promoted skill becomes discoverable
			if app.Navigator != nil {
				app.Navigator.Refresh()
			}

			return map[string]any{
				"promoted_skill": skillID,
				"name":           skill.Name,
				"capability":     skill.Capability,
				"outcome":        outcome,
				"message":        "skill is now discoverable and injectable",
			}, nil
		},
	}
	s.registerListPendingSkills()
	s.Actions["debug_dump"] = Action{
		Name:        "debug_dump",
		Description: "Get a goroutine stack dump for debugging hangs.",
		Handler: func(ctx context.Context, app *App, args map[string]any) (any, error) {
			buf := make([]byte, 1024*1024)
			n := runtime.Stack(buf, true)
			return map[string]string{"stack": string(buf[:n])}, nil
		},
	}

	registry.Register(s)
}

// registerListPendingSkills adds the list_pending_skills action (Trial Skill
// Instant-Use, docs/completed/2026-10-24/TRIAL_SKILL_INSTANT_USE_DESIGN.md §4.1). Extracted
// from registerAdminSubsystem to keep it within the size ratchet.
func (s *Subsystem) registerListPendingSkills() {
	s.Actions["list_pending_skills"] = Action{
		Name:        "list_pending_skills",
		Description: "List pending (unverified) external skills in the staging area. Returns full skill objects with a Trial flag — submit any of them via session_skills to use immediately without promotion. See docs/completed/2026-10-24/TRIAL_SKILL_INSTANT_USE_DESIGN.md.",
		Parameters: map[string]any{
			"query": "string (optional) - substring filter on skill name or description",
		},
		Handler: func(ctx context.Context, app *App, args map[string]any) (any, error) {
			query := strings.ToLower(strArg(args, "query"))
			app.Registry.Mu.RLock()
			defer app.Registry.Mu.RUnlock()
			if len(app.Registry.PendingSkills) == 0 {
				return map[string]any{"pending_skills": []any{}, "count": 0, "message": "no pending skills in staging"}, nil
			}
			results := make([]map[string]any, 0, len(app.Registry.PendingSkills))
			for id, skill := range app.Registry.PendingSkills {
				if query != "" && !strings.Contains(strings.ToLower(skill.Name), query) && !strings.Contains(strings.ToLower(skill.Description), query) {
					continue
				}
				skillCopy := *skill
				skillCopy.Trial = true
				results = append(results, map[string]any{
					"id":          id,
					"name":        skill.Name,
					"description": skill.Description,
					"capability":  skill.Capability,
					"trial":       true,
					"skill":       skillCopy,
				})
			}
			return map[string]any{
				"pending_skills": results,
				"count":          len(results),
				"message":        "submit any skill via session_skills to trial-use it without promotion",
			}, nil
		},
	}
}
