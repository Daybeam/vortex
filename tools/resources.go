package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/daybeam/vortex/config"
)

const (
	resourceURIScheme = "orchestrator"
	sopURIPrefix      = "orchestrator://sops/"
	skillURIPrefix    = "orchestrator://skills/"
	pendingURIPrefix  = "orchestrator://skills/pending/"
	taskURIPrefix     = "orchestrator://tasks/"
)

// RegisterResources registers MCP resources on the server, branching by app.Tier
// for visibility. Called from RegisterTier1 so both RegisterAll (admin) and
// direct RegisterTier1 (public) invocations get the resource surface.
func RegisterResources(s *server.MCPServer, app *App) {
	registerSOPResources(s, app)
	registerSkillResources(s, app)
	registerTaskResources(s, app)
	registerDecisionsResource(s, app)
	registerWorkspaceResource(s, app)
	registerMCPProxyResources(s, app)
	if app.Tier != TierPublic {
		registerPendingSkillResources(s, app)
	}
}

// --- SOP Resources ---

func registerSOPResources(s *server.MCPServer, app *App) {
	tmpl := mcp.NewResourceTemplate(
		"orchestrator://sops/{id}",
		"SOP",
		mcp.WithTemplateDescription("Standard Operating Procedure workflow template"),
		mcp.WithTemplateMIMEType("application/json"),
	)
	s.AddResourceTemplate(tmpl, func(ctx context.Context, req mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
		uri := req.Params.URI
		if !strings.HasPrefix(uri, sopURIPrefix) {
			return nil, fmt.Errorf("unknown resource URI: %s", uri)
		}
		id := strings.TrimPrefix(uri, sopURIPrefix)
		if id == "" || strings.Contains(id, "/") {
			return nil, fmt.Errorf("invalid SOP ID in URI: %s", uri)
		}
		app.Registry.Mu.RLock()
		sop, ok := app.Registry.SOPs[id]
		app.Registry.Mu.RUnlock()
		if !ok {
			return nil, fmt.Errorf("SOP not found: %s", id)
		}
		data, err := json.MarshalIndent(sop, "", "  ")
		if err != nil {
			return nil, fmt.Errorf("marshal SOP: %w", err)
		}
		return []mcp.ResourceContents{
			mcp.TextResourceContents{
				URI:     uri,
				MIMEType: "application/json",
				Text:    string(data),
			},
		}, nil
	})
}

// --- Skill Resources ---

func registerSkillResources(s *server.MCPServer, app *App) {
	tmpl := mcp.NewResourceTemplate(
		"orchestrator://skills/{name}",
		"Skill",
		mcp.WithTemplateDescription("Skill definition with SKILL.md and references"),
		mcp.WithTemplateMIMEType("text/markdown"),
	)
	s.AddResourceTemplate(tmpl, func(ctx context.Context, req mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
		uri := req.Params.URI
		if !strings.HasPrefix(uri, skillURIPrefix) {
			return nil, fmt.Errorf("unknown resource URI: %s", uri)
		}
		name := strings.TrimPrefix(uri, skillURIPrefix)
		if strings.HasPrefix(name, "pending/") {
			if EffectiveTier(ctx, app) != TierAdmin {
				return nil, fmt.Errorf("permission denied: pending skills require admin tier")
			}
			return readPendingSkill(app, strings.TrimPrefix(name, "pending/"), uri)
		}
		if name == "" || strings.Contains(name, "/") {
			return nil, fmt.Errorf("invalid skill name in URI: %s", uri)
		}
		return readSkill(app, name, uri)
	})
}

func registerPendingSkillResources(s *server.MCPServer, app *App) {
	tmpl := mcp.NewResourceTemplate(
		"orchestrator://skills/pending/{name}",
		"Pending Skill",
		mcp.WithTemplateDescription("Unverified external skill awaiting promotion"),
		mcp.WithTemplateMIMEType("text/markdown"),
	)
	s.AddResourceTemplate(tmpl, func(ctx context.Context, req mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
		uri := req.Params.URI
		if !strings.HasPrefix(uri, pendingURIPrefix) {
			return nil, fmt.Errorf("unknown resource URI: %s", uri)
		}
		name := strings.TrimPrefix(uri, pendingURIPrefix)
		if name == "" || strings.Contains(name, "/") {
			return nil, fmt.Errorf("invalid pending skill name in URI: %s", uri)
		}
		if EffectiveTier(ctx, app) != TierAdmin {
			return nil, fmt.Errorf("permission denied: pending skills require admin tier")
		}
		return readPendingSkill(app, name, uri)
	})
}

func readSkill(app *App, name, uri string) ([]mcp.ResourceContents, error) {
	app.Registry.Mu.RLock()
	skill, ok := app.Registry.Skills[name]
	app.Registry.Mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("skill not found: %s", name)
	}
	return skillToResourceContents(skill, uri)
}

func readPendingSkill(app *App, name, uri string) ([]mcp.ResourceContents, error) {
	app.Registry.Mu.RLock()
	skill, ok := app.Registry.PendingSkills[name]
	app.Registry.Mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("pending skill not found: %s", name)
	}
	return skillToResourceContents(skill, uri)
}

func skillToResourceContents(skill *config.Skill, uri string) ([]mcp.ResourceContents, error) {
	skillDir := skill.SkillDir
	if skillDir == "" {
		return nil, fmt.Errorf("skill directory not configured for: %s", skill.Name)
	}
	skillMDPath := filepath.Join(skillDir, "SKILL.md")
	content, err := os.ReadFile(skillMDPath)
	if err != nil {
		return nil, fmt.Errorf("read SKILL.md: %w", err)
	}
	var refs []string
	if skill.Manifest != nil {
		refs = skill.Manifest.References
	}
	if len(refs) == 0 {
		refs = listReferenceFiles(skillDir)
	}
	var sb strings.Builder
	sb.WriteString(string(content))
	if len(refs) > 0 {
		sb.WriteString("\n\n## Reference Files\n\n")
		for _, r := range refs {
			sb.WriteString(fmt.Sprintf("- %s\n", r))
		}
	}
	return []mcp.ResourceContents{
		mcp.TextResourceContents{
			URI:     uri,
			MIMEType: "text/markdown",
			Text:    sb.String(),
		},
	}, nil
}

func listReferenceFiles(skillDir string) []string {
	refDir := filepath.Join(skillDir, "references")
	entries, err := os.ReadDir(refDir)
	if err != nil {
		return nil
	}
	var refs []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".md") {
			refs = append(refs, "references/"+e.Name())
		}
	}
	sort.Strings(refs)
	return refs
}

// --- P2: Skills Tools ---

func registerSkillsListTool(s *server.MCPServer, app *App) {
	tool := mcp.NewTool(
		"orchestrator_skills_list",
		mcp.WithDescription("List all available skills with name, description, and file manifest. Returns promoted skills only (pending skills excluded)."),
	)
	app.register(s, tool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		app.Registry.Mu.RLock()
		names := make([]string, 0, len(app.Registry.Skills))
		for name := range app.Registry.Skills {
			names = append(names, name)
		}
		sort.Strings(names)
		type skillItem struct {
			Name        string   `json:"name"`
			Description string   `json:"description"`
			Capability  string   `json:"capability,omitempty"`
			Domain      string   `json:"domain,omitempty"`
			References  []string `json:"references,omitempty"`
		}
		items := make([]skillItem, 0, len(names))
		for _, name := range names {
			sk := app.Registry.Skills[name]
			var refs []string
			if sk.Manifest != nil {
				refs = sk.Manifest.References
			}
			if refs == nil {
				refs = listReferenceFiles(sk.SkillDir)
			}
			items = append(items, skillItem{
				Name:        sk.Name,
				Description: sk.Description,
				Capability:  sk.Capability,
				Domain:      sk.Domain,
				References:  refs,
			})
		}
		app.Registry.Mu.RUnlock()
		return jsonOK(map[string]any{
			"skills": items,
			"count":  len(items),
		})
	})
}

func registerSkillsGetTool(s *server.MCPServer, app *App) {
	tool := mcp.NewTool(
		"orchestrator_skills_get",
		mcp.WithDescription("Get detailed information about a specific skill, including metadata, SKILL.md content, and reference file list."),
		mcp.WithString("name", mcp.Required(), mcp.Description("Skill name")),
	)
	app.register(s, tool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		name := strArg(req.Params.Arguments, "name")
		if name == "" {
			return errResult("skill name is required")
		}
		app.Registry.Mu.RLock()
		skill, ok := app.Registry.Skills[name]
		app.Registry.Mu.RUnlock()
		if !ok {
			return errResult(fmt.Sprintf("skill not found: %s", name))
		}
		skillDir := skill.SkillDir
		if skillDir == "" {
			return errResult(fmt.Sprintf("skill directory not configured for: %s", name))
		}
		skillMDPath := filepath.Join(skillDir, "SKILL.md")
		content, err := os.ReadFile(skillMDPath)
		if err != nil {
			return errResult(fmt.Sprintf("read SKILL.md: %v", err))
		}
		var refs []string
		if skill.Manifest != nil {
			refs = skill.Manifest.References
		}
		if refs == nil {
			refs = listReferenceFiles(skillDir)
		}
		type skillDetail struct {
			Name        string   `json:"name"`
			Description string   `json:"description"`
			Capability  string   `json:"capability,omitempty"`
			Domain      string   `json:"domain,omitempty"`
			Source      string   `json:"source,omitempty"`
			Requires    []string `json:"requires,omitempty"`
			References  []string `json:"references,omitempty"`
			SkillMD     string   `json:"skill_md"`
			URI         string   `json:"uri"`
		}
		detail := skillDetail{
			Name:        skill.Name,
			Description: skill.Description,
			Capability:  skill.Capability,
			Domain:      skill.Domain,
			Source:      string(skill.Source),
			Requires:    skill.Requires,
			References:  refs,
			SkillMD:     string(content),
			URI:         skillURIPrefix + name,
		}
		return jsonOK(detail)
	})
}

// --- P3: Tasks Protocol Surface ---

// taskToMCP maps our GraphStatus to mcp.TaskStatus and builds an mcp.Task
// from a status map (returned by Scheduler.GetStatus / ListGraphs).
func taskToMCP(taskID, graphStatus string) mcp.Task {
	status := mapGraphStatusToMCP(graphStatus)
	return mcp.NewTask(taskID,
		mcp.WithTaskStatus(status),
		mcp.WithTaskPollInterval(2000),
	)
}

func mapGraphStatusToMCP(s string) mcp.TaskStatus {
	switch s {
	case "running", "suspended", "orphaned":
		return mcp.TaskStatusWorking
	case "pending_review", "blocked":
		return mcp.TaskStatusInputRequired
	case "completed", "completed_with_skips":
		return mcp.TaskStatusCompleted
	case "failed":
		return mcp.TaskStatusFailed
	case "cancelled":
		return mcp.TaskStatusCancelled
	default:
		return mcp.TaskStatusWorking
	}
}

func registerTaskResources(s *server.MCPServer, app *App) {
	tmpl := mcp.NewResourceTemplate(
		"orchestrator://tasks/{id}",
		"Task",
		mcp.WithTemplateDescription("Task status and metadata"),
		mcp.WithTemplateMIMEType("application/json"),
	)
	s.AddResourceTemplate(tmpl, func(ctx context.Context, req mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
		uri := req.Params.URI
		if !strings.HasPrefix(uri, taskURIPrefix) {
			return nil, fmt.Errorf("unknown resource URI: %s", uri)
		}
		id := strings.TrimPrefix(uri, taskURIPrefix)
		if id == "" || strings.Contains(id, "/") {
			return nil, fmt.Errorf("invalid task ID in URI: %s", uri)
		}
		if DenyIfNotOwner(ctx, app, id) {
			return nil, fmt.Errorf("task not found: %s", id)
		}
		status, ok := app.Scheduler.GetStatus(id, "summary")
		if !ok {
			return nil, fmt.Errorf("task not found: %s", id)
		}
		data, err := json.MarshalIndent(status, "", "  ")
		if err != nil {
			return nil, fmt.Errorf("marshal task status: %w", err)
		}
		return []mcp.ResourceContents{
			mcp.TextResourceContents{
				URI:     uri,
				MIMEType: "application/json",
				Text:    string(data),
			},
		}, nil
	})
}

func registerTasksListTool(s *server.MCPServer, app *App) {
	tool := mcp.NewTool(
		"orchestrator_tasks_list",
		mcp.WithDescription("List all active tasks with their current status. Returns task_id, status, and progress for each running or recently completed task."),
	)
	app.register(s, tool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		graphs := app.Scheduler.ListGraphs()
		type taskItem struct {
			TaskID   string `json:"task_id"`
			Status   string `json:"status"`
			Progress string `json:"progress,omitempty"`
			MCPTask  mcp.Task `json:"mcp_task"`
		}
		items := make([]taskItem, 0, len(graphs))
		for _, g := range graphs {
			id, _ := g["task_id"].(string)
			status, _ := g["status"].(string)
			progress, _ := g["progress"].(string)
			if DenyIfNotOwner(ctx, app, id) {
				continue
			}
			items = append(items, taskItem{
				TaskID:   id,
				Status:   status,
				Progress: progress,
				MCPTask:  taskToMCP(id, status),
			})
		}
		return jsonOK(map[string]any{
			"tasks": items,
			"count": len(items),
		})
	})
}

// --- P4: Decisions Resource ---

func registerDecisionsResource(s *server.MCPServer, app *App) {
	tmpl := mcp.NewResourceTemplate(
		"orchestrator://tasks/{id}/decisions",
		"Task Decisions",
		mcp.WithTemplateDescription("Pending decisions for a task (read-only view)"),
		mcp.WithTemplateMIMEType("application/json"),
	)
	s.AddResourceTemplate(tmpl, func(ctx context.Context, req mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
		uri := req.Params.URI
		if !strings.HasPrefix(uri, taskURIPrefix) {
			return nil, fmt.Errorf("unknown resource URI: %s", uri)
		}
		path := strings.TrimPrefix(uri, taskURIPrefix)
		id, rest, ok := strings.Cut(path, "/")
		if !ok || rest != "decisions" {
			return nil, fmt.Errorf("invalid decisions URI: %s", uri)
		}
		if DenyIfNotOwner(ctx, app, id) {
			return nil, fmt.Errorf("task not found: %s", id)
		}
		status, ok := app.Scheduler.GetStatus(id, "full")
		if !ok {
			return nil, fmt.Errorf("task not found: %s", id)
		}
		decisions, _ := status["decisions"].([]map[string]any)
		data, err := json.MarshalIndent(map[string]any{
			"task_id":   id,
			"decisions": decisions,
		}, "", "  ")
		if err != nil {
			return nil, fmt.Errorf("marshal decisions: %w", err)
		}
		return []mcp.ResourceContents{
			mcp.TextResourceContents{
				URI:     uri,
				MIMEType: "application/json",
				Text:    string(data),
			},
		}, nil
	})
}
