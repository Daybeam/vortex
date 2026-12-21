package api

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/daybeam/vortex/config"
)

// "/mcp" — the operator toggle for the MCP pool, from chat.
//
// Split out of chat_slash.go (file size ratchet): this is a self-contained
// command family with its own write path, and it is the only chat command that
// persists a whole definition rather than starting work.

// cmdMCP implements "/mcp" — list the MCP pool with each member's operator
// toggle state, and flip it. Admin-gated (adminCommands). The write path reuses
// the web UI's whole-definition replace (/api/config/update-mcp → CommitOps
// /mcps/{id}), so every unrelated field survives.
// See docs/completed/2026-10-22/MCP_TOOL_TOGGLE_DESIGN.md.
func (h *ChatHandler) cmdMCP(arg string) (bool, string) {
	if h.App == nil || h.App.Registry == nil {
		return true, "Error: registry not available."
	}
	f := strings.Fields(arg)
	if len(f) == 0 {
		return true, h.mcpList()
	}
	switch f[0] {
	case "on", "off":
		if len(f) < 2 {
			return true, "Usage: /mcp on|off <mcp_id>"
		}
		disabled := f[0] == "off"
		return h.commitMCP(f[1], func(m *config.MCPDef) { m.Disabled = disabled },
			fmt.Sprintf("disabled=%t", disabled))
	case "on-tool", "off-tool":
		if len(f) < 3 {
			return true, "Usage: /mcp on-tool|off-tool <mcp_id> <tool_name>"
		}
		add := f[0] == "off-tool"
		return h.commitMCP(f[1], func(m *config.MCPDef) {
			m.DisabledTools = toggleMember(m.DisabledTools, f[2], add)
		}, f[0]+" "+f[2])
	default:
		return true, "Usage:\n  /mcp\n  /mcp on|off <mcp_id>\n  /mcp on-tool|off-tool <mcp_id> <tool_name>"
	}
}

// mcpList renders the MCP pool with each member's toggle state.
func (h *ChatHandler) mcpList() string {
	h.App.Registry.Mu.RLock()
	defer h.App.Registry.Mu.RUnlock()
	if len(h.App.Registry.MCPs) == 0 {
		return "No MCPs registered."
	}
	ids := make([]string, 0, len(h.App.Registry.MCPs))
	for id := range h.App.Registry.MCPs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var lines []string
	for _, id := range ids {
		m := h.App.Registry.MCPs[id]
		state := "on"
		if m.Disabled {
			state = "OFF"
		}
		line := fmt.Sprintf("  %s [%s] tools=%d", id, state, len(m.AvailableTools))
		if len(m.DisabledTools) > 0 {
			line += " disabled_tools=" + strings.Join(m.DisabledTools, ",")
		}
		lines = append(lines, line)
	}
	return fmt.Sprintf("MCPs (%d):\n%s", len(ids), strings.Join(lines, "\n"))
}

// commitMCP applies mutate to a COPY of the MCP definition and persists it via
// the web UI's whole-replace path. Mutating a copy keeps the live registry
// untouched until the commit reloads it, so a failed marshal changes nothing.
func (h *ChatHandler) commitMCP(mcpID string, mutate func(*config.MCPDef), what string) (bool, string) {
	def := h.App.Registry.GetMCP(mcpID)
	if def == nil {
		return true, fmt.Sprintf("MCP %q not found.", mcpID)
	}
	cp := *def
	mutate(&cp)
	data, err := json.Marshal(&cp)
	if err != nil {
		return true, fmt.Sprintf("Error marshaling MCP %q: %v", mcpID, err)
	}
	ops := []config.PatchOp{{Op: config.OpAdd, Path: "/mcps/" + mcpID, Value: json.RawMessage(data)}}
	if err := h.App.Registry.CommitOps(ops, "chat_user", ""); err != nil {
		return true, fmt.Sprintf("Error saving MCP %q: %v", mcpID, err)
	}
	return true, fmt.Sprintf("✅ MCP %q updated (%s).", mcpID, what)
}

// toggleMember returns list with name added (add=true) or removed (add=false),
// preserving order and de-duplicating.
func toggleMember(list []string, name string, add bool) []string {
	out := make([]string, 0, len(list)+1)
	for _, v := range list {
		if v != name {
			out = append(out, v)
		}
	}
	if add {
		out = append(out, name)
	}
	return out
}
