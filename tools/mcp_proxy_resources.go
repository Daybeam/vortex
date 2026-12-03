package tools

import (
	"context"
	"fmt"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/daybeam/vortex/config"
)

const mcpProxyURIPrefix = "orchestrator://mcp/"

// registerMCPProxyResources registers a resource template that proxies reads
// to downstream MCP servers. Downstream resources discovered during the
// spawner's discovery cycle are re-exposed under
// orchestrator://mcp/{server-id}/{original-uri} URIs.
//
// Permission matrix:
//   - admin tier: all downstream resources visible
//   - public tier: downstream resources hidden (deny-case: 404, not silent)
//
// Design ref: docs/completed/2026-12-02/MCP_PROTOCOL_SURFACE_UPGRADE_PLAN.md §8
func registerMCPProxyResources(s *server.MCPServer, app *App) {
	tmpl := mcp.NewResourceTemplate(
		"orchestrator://mcp/{server_id}/{path}",
		"MCP Proxy",
		mcp.WithTemplateDescription("Proxy resource for downstream MCP servers"),
	)
	s.AddResourceTemplate(tmpl, func(ctx context.Context, req mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
		uri := req.Params.URI
		if !strings.HasPrefix(uri, mcpProxyURIPrefix) {
			return nil, fmt.Errorf("unknown resource URI: %s", uri)
		}

		// Permission check: public tier cannot access downstream resources.
		if EffectiveTier(ctx, app) == TierPublic {
			return nil, fmt.Errorf("permission denied: downstream MCP resources require admin tier")
		}

		// Parse orchestrator://mcp/{server-id}/{original-uri}
		rest := strings.TrimPrefix(uri, mcpProxyURIPrefix)
		parts := strings.SplitN(rest, "/", 2)
		if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
			return nil, fmt.Errorf("invalid MCP proxy URI: %s", uri)
		}
		serverID := parts[0]
		originalURI := parts[1]

		// Find the downstream MCP definition.
		app.Registry.Mu.RLock()
		mcpDef := app.Registry.MCPs[serverID]
		app.Registry.Mu.RUnlock()

		if mcpDef == nil {
			return nil, fmt.Errorf("downstream MCP not found: %s", serverID)
		}

		// Verify the original URI is in the discovered resource list (deny
		// unregistered URIs — don't proxy arbitrary reads).
		if !isKnownDownstreamURI(mcpDef, originalURI) {
			return nil, fmt.Errorf("resource not discovered: %s", originalURI)
		}

		// Lazy read: forward resources/read to the downstream MCP.
		content, err := proxyResourceRead(ctx, app, mcpDef, originalURI)
		if err != nil {
			return nil, fmt.Errorf("proxy read: %w", err)
		}

		return []mcp.ResourceContents{
			mcp.TextResourceContents{
				URI:     uri,
				MIMEType: content.MIMEType,
				Text:    content.Text,
			},
		}, nil
	})
}

// isKnownDownstreamURI checks whether a URI was discovered in the downstream
// MCP's resource list or resource templates.
func isKnownDownstreamURI(mcpDef *config.MCPDef, originalURI string) bool {
	for _, r := range mcpDef.ResourceDefinitions {
		if r.URI == originalURI {
			return true
		}
	}
	for _, t := range mcpDef.ResourceTemplates {
		if resourceTemplateMatches(t.URI, originalURI) {
			return true
		}
	}
	return false
}

// resourceTemplateMatches checks if a concrete URI matches a URI template
// (e.g. "file:///{path}" matches "file:///foo.txt"). Simple wildcard match
// on the {var} segments.
func resourceTemplateMatches(template, uri string) bool {
	if template == uri {
		return true
	}
	// Convert template to a prefix match: split on first { and compare prefix
	idx := strings.Index(template, "{")
	if idx < 0 {
		return false
	}
	prefix := template[:idx]
	return strings.HasPrefix(uri, prefix)
}

// proxyResourceContent holds the result of a proxied resources/read call.
type proxyResourceContent struct {
	MIMEType string
	Text     string
}

// proxyResourceRead forwards a resources/read request to a downstream MCP
// server via the spawner's MCP client manager. This is a lazy read — only
// performed when a client actually requests the resource.
func proxyResourceRead(ctx context.Context, app *App, mcpDef *config.MCPDef, originalURI string) (*proxyResourceContent, error) {
	if app.Scheduler == nil {
		return nil, fmt.Errorf("scheduler not available")
	}

	// Use the spawner's MCP client to forward the read request.
	spawner := app.Scheduler.GetSpawner()
	if spawner == nil {
		return nil, fmt.Errorf("spawner not available")
	}

	cli, err := spawner.GetMCPClient(ctx, mcpDef)
	if err != nil {
		return nil, fmt.Errorf("get MCP client: %w", err)
	}
	if cli == nil {
		return nil, fmt.Errorf("MCP client not connected: %s", mcpDef.ID)
	}

	res, err := cli.SendRequest(ctx, "resources/read", map[string]any{
		"uri": originalURI,
	})
	if err != nil {
		return nil, fmt.Errorf("resources/read: %w", err)
	}

	return parseResourceReadResponse(res)
}

// parseResourceReadResponse extracts text content from a resources/read
// JSON-RPC response.
func parseResourceReadResponse(res any) (*proxyResourceContent, error) {
	m, ok := res.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("unexpected response type")
	}
	contents, ok := m["contents"].([]any)
	if !ok || len(contents) == 0 {
		return nil, fmt.Errorf("no contents in resources/read response")
	}
	entry, ok := contents[0].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("invalid content entry")
	}
	text, _ := entry["text"].(string)
	mimeType, _ := entry["mimeType"].(string)
	if mimeType == "" {
		mimeType = "text/plain"
	}
	return &proxyResourceContent{MIMEType: mimeType, Text: text}, nil
}
