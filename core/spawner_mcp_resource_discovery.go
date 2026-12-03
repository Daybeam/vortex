//go:build !android

package core

import (
	"context"
	"log/slog"

	"github.com/daybeam/vortex/client"
	"github.com/daybeam/vortex/config"
)

// discoverDownstreamResources queries resources/list and resources/templates/list
// from a downstream MCP server during the discovery cycle. Failures are non-fatal:
// the MCP still has its tools. Results are stored in MCPDef.ResourceDefinitions
// and MCPDef.ResourceTemplates for proxy re-exposure.
func discoverDownstreamResources(ctx context.Context, cli *client.MCPClient, mcp *config.MCPDef) {
	resources, err := cli.SendRequest(ctx, "resources/list", map[string]any{})
	if err != nil {
		slog.Debug("resources/list failed — MCP will have 0 resources",
			"mcp", mcp.ID, "error", err.Error())
	} else {
		mcp.ResourceDefinitions = parseResourceListResponse(resources, mcp.ID)
	}

	templates, err := cli.SendRequest(ctx, "resources/templates/list", map[string]any{})
	if err != nil {
		slog.Debug("resources/templates/list failed — MCP will have 0 resource templates",
			"mcp", mcp.ID, "error", err.Error())
	} else {
		mcp.ResourceTemplates = parseResourceListResponse(templates, mcp.ID)
	}
}

// parseResourceListResponse extracts ResourceDef entries from a resources/list
// or resources/templates/list JSON-RPC response.
func parseResourceListResponse(res any, mcpID string) []config.ResourceDef {
	m, ok := res.(map[string]any)
	if !ok {
		return nil
	}

	var rawList []any
	if r, ok := m["resources"].([]any); ok {
		rawList = r
	} else if t, ok := m["resourceTemplates"].([]any); ok {
		rawList = t
	}

	defs := make([]config.ResourceDef, 0, len(rawList))
	for _, item := range rawList {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		rd := config.ResourceDef{}
		rd.URI, _ = entry["uri"].(string)
		rd.Name, _ = entry["name"].(string)
		rd.Description, _ = entry["description"].(string)
		rd.MIMEType, _ = entry["mimeType"].(string)
		if rd.URI != "" {
			defs = append(defs, rd)
		}
	}
	return defs
}
