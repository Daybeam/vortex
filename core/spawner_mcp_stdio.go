//go:build !android

package core

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/daybeam/vortex/client"
	"github.com/daybeam/vortex/config"
	"github.com/daybeam/vortex/core/jit"
	"github.com/daybeam/vortex/core/obs"
	"github.com/daybeam/vortex/schemas"
)

// discoverStdioMCP runs tools/list discovery for a single stdio MCP if not
// already cached. Returns true if the MCP is usable (has tools, discovered or
// cached); false if the client cannot be started and no tools are cached.
//
// Extracted from buildMCPServers (2026-10-19) to fix the timing race where
// Route() at spawner_prepare.go:101 read AvailableTools before tools/list
// discovery, causing cold-start tasks to route against an empty tool set.
// Now called from ensureMCPDiscovery BEFORE Route, and from buildMCPServers
// (idempotent: the len(FullToolDefinitions)==0 guard skips re-discovery).
//
// Caller MUST hold the per-MCP discoveryLock (audit H8) to serialize
// concurrent discovery + FullToolDefinitions read/write.
func (s *Spawner) discoverStdioMCP(ctx context.Context, mcp *config.MCPDef, taskID string) bool {
	cli, err := s.mcpMgr.ensureMCPClient(ctx, mcp, taskID)
	if err != nil {
		// FIX (2026-08-30): Log and continue with cached tools if available.
		s.logger.Log(obs.EventMCPOffline, taskID, "", map[string]any{
			"mcp":          mcp.ID,
			"error":        err.Error(),
			"cached_tools": len(mcp.FullToolDefinitions),
		})
		return len(mcp.FullToolDefinitions) > 0
	}

	if cli == nil {
		return true
	}

	if len(mcp.FullToolDefinitions) > 0 {
		s.refreshStdioMCPFingerprint(ctx, mcp, cli, taskID)
		return true
	}

	discCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	// audit M7: don't defer cancel() — caller pattern expects explicit cancel.
	// FIX (2026-08-15): Prioritize tools/list (modern) over list_tools (legacy).
	res, err := cli.SendRequest(discCtx, "tools/list", map[string]any{})
	if err != nil {
		res, err = cli.SendRequest(discCtx, "list_tools", map[string]any{})
	}

	if err != nil {
		// #18 (eval §8.31): Surface at ERROR level so it's visible in standard logs.
		slog.Error("MCP tools/list discovery failed — MCP will have 0 tools",
			"mcp", mcp.ID,
			"error", err.Error(),
			"task", taskID)
		s.logger.Log(obs.EventMCPDiscoveryFailed, taskID, "", map[string]any{
			"mcp":   mcp.ID,
			"error": err.Error(),
		})
		cancel()
		return false
	}

	var toolsRaw []any
	if m, ok := res.(map[string]any); ok {
		if tr, ok := m["tools"].([]any); ok && len(tr) > 0 {
			toolsRaw = tr
		}
	}
	if toolsRaw == nil {
		cancel()
		return false
	}

	s.registry.Mu.Lock()
	newDefs, newNames := parseToolsListResponse(toolsRaw, mcp.ID)
	mcp.FullToolDefinitions = newDefs
	mcp.AvailableTools = newNames
	s.registry.Mu.Unlock()

	// P6: Discover downstream resources and resource templates in parallel
	// with tools/list. Failure is non-fatal — the MCP still has its tools.
	discoverDownstreamResources(discCtx, cli, mcp)

	mcp.SchemaFingerprint = schemas.ComputeSchemaFingerprint(mcp.FullToolDefinitions)
	mcp.SurfaceFingerprint = schemas.ComputeSurfaceFingerprint(mcp.FullToolDefinitions)
	mcp.FingerprintAt = time.Now()

	mcp.InitFilter()
	// C1 fix (2026-10-19): nil check — toolRouter may not be initialized
	// in test contexts or early startup before NewSpawner completes wiring.
	if s.toolRouter != nil {
		s.toolRouter.RefreshToolEmbeddings(ctx, s.registry)
	}
	s.logger.Log(obs.EventMCPOnline, taskID, "", map[string]any{
		"mcp":   mcp.ID,
		"count": len(mcp.FullToolDefinitions),
	})
	cancel()
	return true
}

func (s *Spawner) refreshStdioMCPFingerprint(ctx context.Context, mcp *config.MCPDef, cli *client.MCPClient, taskID string) {
	discCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	res, err := cli.SendRequest(discCtx, "tools/list", map[string]any{})
	if err != nil {
		res, err = cli.SendRequest(discCtx, "list_tools", map[string]any{})
	}
	if err != nil {
		return
	}

	var toolsRaw []any
	if m, ok := res.(map[string]any); ok {
		if tr, ok := m["tools"].([]any); ok {
			toolsRaw = tr
		}
	}
	if toolsRaw == nil {
		return
	}

	newDefs, newNames := parseToolsListResponse(toolsRaw, mcp.ID)
	newSchemaHash := schemas.ComputeSchemaFingerprint(newDefs)
	newSurfaceHash := schemas.ComputeSurfaceFingerprint(newDefs)

	schemaChanged := newSchemaHash != mcp.SchemaFingerprint
	surfaceOnlyChanged := !schemaChanged && newSurfaceHash != mcp.SurfaceFingerprint

	if !schemaChanged && !surfaceOnlyChanged {
		return
	}

	s.registry.Mu.Lock()
	oldDefs := mcp.FullToolDefinitions
	mcp.FullToolDefinitions = newDefs
	mcp.AvailableTools = newNames
	mcp.SchemaFingerprint = newSchemaHash
	mcp.SurfaceFingerprint = newSurfaceHash
	mcp.FingerprintAt = time.Now()
	s.registry.Mu.Unlock()

	detail := map[string]any{
		"mcp":             mcp.ID,
		"old_schema_hash": oldSchemaHashForLog(mcp, schemaChanged),
		"new_schema_hash": newSchemaHash,
		"surface_only":    surfaceOnlyChanged,
	}
	if schemaChanged {
		detail["diff"] = schemas.FingerprintDiff(oldDefs, newDefs)
	}
	s.logger.Log(obs.EventMCPToolsChanged, taskID, "", detail)

	mcp.InitFilter()
	if s.toolRouter != nil {
		s.toolRouter.RefreshToolEmbeddings(ctx, s.registry)
	}
}

// ensureMCPDiscovery runs tools/list discovery for all stdio MCP bindings
// BEFORE Route() so that Route sees populated AvailableTools on cold start.
//
// FIX (2026-10-19): timing race. Route() at spawner_prepare.go:101 read
// AvailableTools before buildMCPServers' discovery at spawner_mcp.go:223,
// causing cold-start tasks to route against an empty tool set (only
// always_include tools survived). This restores the documented contract
// ("cache populated once during spawner initialization, reused across
// steps" per docs/architecture/architecture-mcp-gaps.md §3).
//
// Only discovers stdio MCPs (mcp.Command != ""). Remote MCP discovery
// stays in buildMCPServers (provider-dependent: skips Anthropic passthrough).
// Idempotent: discoverStdioMCP skips MCPs with FullToolDefinitions populated.
func (s *Spawner) ensureMCPDiscovery(ctx context.Context, hub *ContextHub, taskID string, bindings []config.MCPBinding) {
	for _, b := range bindings {
		mcp := hub.GetMCP(b.MCPID)
		if mcp == nil || mcp.Command == "" {
			continue // remote MCPs (mcp.URL) handled in buildMCPServers
		}
		// Operator toggle (level A): never discover a disabled MCP.
		if !mcpActive(mcp) {
			continue
		}
		// C1 fix (2026-10-19): don't check FullToolDefinitions here (outside
		// the lock) — concurrent discovery could be appending to it right now,
		// causing a data race. The idempotency check inside discoverStdioMCP
		// (under the lock) handles skip-already-discovered correctly.
		dLock := s.mcpMgr.discoveryLock(mcp.ID)
		dLock.Lock()
		s.discoverStdioMCP(ctx, mcp, taskID)
		dLock.Unlock()
	}
}

// ensureMCPDiscoveryForRole is the ContextHub-free form, resolved against the
// registry. Called by RequestPlanning before the planner renders its tool
// catalog: planning happens before any step exists, so without this the planner
// sees AvailableTools == nil for every MCP and can only either emit an empty
// catalog (rejected by ParsePlanDAG as "tool catalog unavailable") or invent
// tool names.
//
// The planner is supposed to be the one component that sees every capability,
// so its catalog must not depend on a step having run first. Discovery is
// cached per MCPDef and idempotent, so the first step pays nothing extra.
//
// Returns the number of MCPs whose discovery succeeded, for logging.
func (s *Spawner) ensureMCPDiscoveryForRole(ctx context.Context, roleID, taskID string) int {
	if s == nil || s.registry == nil || s.mcpMgr == nil {
		return 0
	}

	s.registry.Mu.RLock()
	var ids []string
	if r, ok := s.registry.Roles[roleID]; ok && r != nil {
		for _, b := range r.BoundMCPBindings {
			if b.MCPID != "" {
				ids = append(ids, b.MCPID)
			}
		}
	}
	if len(ids) == 0 {
		// The planner role may legitimately bind nothing; then it is planning
		// for a role whose MCPs we do not know. Fall back to every stdio MCP,
		// which is what plannerToolCatalog does for the same case.
		for id, m := range s.registry.MCPs {
			if m != nil && m.Command != "" {
				ids = append(ids, id)
			}
		}
	}
	s.registry.Mu.RUnlock()

	discovered := 0
	for _, id := range ids {
		s.registry.Mu.RLock()
		mcp := s.registry.MCPs[id]
		s.registry.Mu.RUnlock()
		if mcp == nil || mcp.Command == "" {
			continue
		}
		dLock := s.mcpMgr.discoveryLock(mcp.ID)
		dLock.Lock()
		ok := s.discoverStdioMCP(ctx, mcp, taskID)
		dLock.Unlock()
		if ok {
			discovered++
		}
	}
	return discovered
}

// executeEmbeddedMCP reads the embedded JIT script from disk and runs it via
// jit.EmbeddedRunner. The script is expected to define a function named toolName
// (or "run" as default) which is invoked with args. For the common JIT case
// where the script is a self-contained program, toolName is ignored and the
// whole script is executed.
// Moved from spawner_mcp.go during P6 stdio extraction.
func executeEmbeddedMCP(ctx context.Context, mcpDef *config.MCPDef, toolName string, args map[string]any) (any, error) {
	lang := strings.TrimPrefix(mcpDef.Command, jit.EmbeddedCommandPrefix)
	if len(mcpDef.Args) == 0 {
		return nil, fmt.Errorf("embedded MCP %s has no script path", mcpDef.ID)
	}
	scriptBytes, err := os.ReadFile(mcpDef.Args[0])
	if err != nil {
		return nil, fmt.Errorf("embedded MCP %s: read script: %w", mcpDef.ID, err)
	}
	res, err := jit.EmbeddedRunner(ctx, lang, string(scriptBytes))
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"stdout": res.Stdout,
		"stderr": res.Stderr,
		"result": res.Result,
	}, nil
}

