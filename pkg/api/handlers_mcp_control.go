package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/daybeam/vortex/schemas"
)

type mcpControlRequest struct {
	MCPID     string         `json:"mcp_id"`
	ActionID  string         `json:"action_id"`
	Arguments map[string]any `json:"arguments"`
}

type mcpControlResponse struct {
	MCPID    string `json:"mcp_id"`
	ActionID string `json:"action_id"`
	Tool     string `json:"tool"`
	Result   any    `json:"result"`
}

// MCPControlHandler handles POST /api/mcps/control. It only dispatches tools
// that carry io.orchestrator/control metadata, so it cannot become a generic
// arbitrary-tool execution endpoint.
func (h *APIHandler) MCPControlHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req mcpControlRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	req.MCPID = strings.TrimSpace(req.MCPID)
	req.ActionID = strings.TrimSpace(req.ActionID)
	if req.MCPID == "" || req.ActionID == "" {
		http.Error(w, "mcp_id and action_id are required", http.StatusBadRequest)
		return
	}

	h.App.Registry.Mu.RLock()
	mcp := h.App.Registry.MCPs[req.MCPID]
	if mcp == nil {
		mcp = h.App.Registry.DynamicMCPs[req.MCPID]
	}
	var defs []schemas.ToolDefinition
	if mcp != nil {
		defs = mcp.FullToolDefinitions
	}
	disabled := mcp == nil || mcp.Disabled
	var deniedTools []string
	var remoteURL string
	if mcp != nil {
		deniedTools = append(deniedTools, mcp.DisabledTools...)
		remoteURL = mcp.URL
	}
	h.App.Registry.Mu.RUnlock()

	if mcp == nil {
		http.Error(w, "MCP not found", http.StatusNotFound)
		return
	}
	if disabled {
		http.Error(w, "MCP is disabled", http.StatusForbidden)
		return
	}
	if remoteURL != "" {
		http.Error(w, "remote MCP control is not supported", http.StatusNotImplemented)
		return
	}

	var action *schemas.MCPControlAction
	for _, d := range schemas.ControlDescriptorsForTools(defs) {
		if a := d.Action(req.ActionID); a != nil {
			action = a
			break
		}
	}
	if action == nil {
		http.Error(w, "control action not found", http.StatusNotFound)
		return
	}
	if !toolInDefinitions(defs, action.Tool) || containsString(deniedTools, action.Tool) {
		http.Error(w, "control tool is not available", http.StatusForbidden)
		return
	}

	args := req.Arguments
	if args == nil {
		args = action.Args
	}
	if args == nil {
		args = map[string]any{}
	}

	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	cli, err := h.App.Scheduler.GetSpawner().GetMCPClient(ctx, mcp)
	if err != nil {
		http.Error(w, "connect MCP: "+err.Error(), http.StatusBadGateway)
		return
	}
	result, err := cli.SendRequest(ctx, "tools/call", map[string]any{
		"name":      action.Tool,
		"arguments": args,
	})
	if err != nil {
		http.Error(w, "call tool: "+err.Error(), http.StatusBadGateway)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(mcpControlResponse{
		MCPID:    req.MCPID,
		ActionID: req.ActionID,
		Tool:     action.Tool,
		Result:   result,
	})
}

func toolInDefinitions(defs []schemas.ToolDefinition, name string) bool {
	for _, d := range defs {
		if d.Name == name {
			return true
		}
	}
	return false
}

func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}
