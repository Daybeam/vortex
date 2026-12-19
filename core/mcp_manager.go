package core

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/daybeam/vortex/client"
	"github.com/daybeam/vortex/config"
	"github.com/daybeam/vortex/core/obs"
	"github.com/daybeam/vortex/core/redact"
	"github.com/daybeam/vortex/core/sandbox"
	"github.com/daybeam/vortex/core/verify"
	"github.com/daybeam/vortex/pkg/observability"
	"github.com/daybeam/vortex/pkg/safelimits"
	"github.com/daybeam/vortex/schemas"
)

// mcpEnvCache caches os.Getenv results for MCP API key env vars
// (audit P-MED-5: was called per remote MCP tool invocation).
var mcpEnvCache sync.Map

// InvalidateMCPEnvCache clears all cached MCP env var values. Called on
// config hot-reload so cachedGetenv re-reads os.Getenv, picking up .env
// changes. Registered as a reload callback in main.go.
// See docs/completed/2026-10-17/ENV_MIGRATION_HOT_RELOAD_DESIGN.md §change 4.
func InvalidateMCPEnvCache() {
	mcpEnvCache.Range(func(key, _ any) bool {
		mcpEnvCache.Delete(key)
		return true
	})
}

// InvalidateSessionCache clears all cached remote MCP session IDs. Called on
// config hot-reload (R7) so stale sessions from the old config are not reused.
func (m *MCPConnectionManager) InvalidateSessionCache() {
	m.mu.Lock()
	m.remoteSessionCache = make(map[string]string)
	m.sessionCacheOrder = nil
	m.mu.Unlock()
}

// invalidateSessionCacheEntry removes one (mcpID, ownerID) entry from the
// session cache. Called on 401 (R3) so the next request triggers a fresh
// handshake instead of reusing the dead session.
func (m *MCPConnectionManager) invalidateSessionCacheEntry(mcpID, ownerID string) {
	cacheKey := mcpSessionCacheKey(mcpID, ownerID)
	m.mu.Lock()
	delete(m.remoteSessionCache, cacheKey)
	// Remove from sessionCacheOrder (linear scan; order list is bounded by maxMCPCacheSize).
	for i, k := range m.sessionCacheOrder {
		if k == cacheKey {
			m.sessionCacheOrder = append(m.sessionCacheOrder[:i], m.sessionCacheOrder[i+1:]...)
			break
		}
	}
	m.mu.Unlock()
}

func cachedGetenv(key string) string {
	if v, ok := mcpEnvCache.Load(key); ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	// audit L6: LoadOrStore makes the check-then-act atomic. os.Getenv is
	// deterministic so both racing callers compute the same value; this just
	// replaces the non-atomic Load-then-Store idiom. Cache stays effective
	// (os.Getenv runs only on the miss path).
	v, _ := mcpEnvCache.LoadOrStore(key, os.Getenv(key))
	if s, ok := v.(string); ok {
		return s
	}
	return os.Getenv(key) // fallback if cache holds unexpected type
}

// MCPConnectionManager isolates all stdio subprocess handling and JSON-RPC
// transport from the agent execution loop. Extracted from Spawner (Phase 2
// of SPAWNER_REFACTORING_PLAN.md) to improve maintainability and testability.
type MCPConnectionManager struct {
	mu                 sync.Mutex
	processCache       map[string]*client.MCPClient
	remoteSessionCache map[string]string
	sessionCacheOrder  []string // FIFO order of remoteSessionCache keys for LRU eviction
	mcpSpawnFailures   map[string]time.Time
	handshakeLocks     sync.Map // mcpID -> *sync.Mutex; per-ID handshake serialization (audit H4)
	discoveryLocks     sync.Map // mcpID -> *sync.Mutex; per-ID FullToolDefinitions serialization (audit H8)
	registry           *config.Registry
	logger             *obs.Logger
	httpClient         *http.Client // shared for connection pooling (audit H4)
}

// maxMCPCacheSize caps the process/session caches to prevent unbounded growth
// on long-running servers with dynamic MCPs (P-H9 fix). Entries are best-effort
// caches — eviction causes re-connection on next access, not data loss.
const maxMCPCacheSize = 128

// mcpSessionCacheKey builds the remote-session cache key. When ownerID is empty
// (single-user / operator-credential mode), the key is just mcpID — backward
// compatible with pre-multi-tenant behavior. When ownerID is non-empty
// (per-tenant credentials), the key includes the tenant so different tenants
// get isolated Mcp-Session-Id handles (OAUTH §8.2 R4).
//
// The \x00 separator cannot appear in either field (they are normal Go strings
// from config / JWT claims), so the composite key is unambiguous.
func mcpSessionCacheKey(mcpID, ownerID string) string {
	if ownerID == "" {
		return mcpID
	}
	return mcpID + "\x00" + ownerID
}

func NewMCPConnectionManager(registry *config.Registry, logger *obs.Logger) *MCPConnectionManager {
	return &MCPConnectionManager{
		processCache:       make(map[string]*client.MCPClient),
		remoteSessionCache: make(map[string]string),
		mcpSpawnFailures:   make(map[string]time.Time),
		registry:           registry,
		logger:             logger,
		httpClient:         &http.Client{Timeout: 60 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: 100}},
	}
}

// discoveryLock returns a per-MCP-ID mutex for serializing access to
// FullToolDefinitions. This prevents concurrent discovery goroutines from
// racing on the same MCP's tool-definition slice (audit H8).
func (m *MCPConnectionManager) discoveryLock(mcpID string) *sync.Mutex {
	v, _ := m.discoveryLocks.LoadOrStore(mcpID, &sync.Mutex{})
	return v.(*sync.Mutex)
}

// EvictClient removes a cached MCP client, forcing a fresh spawn on next
// ensureMCPClient call. Used by the execution loop's reconnect-on-error path.
func (m *MCPConnectionManager) EvictClient(mcpID string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if cli, ok := m.processCache[mcpID]; ok {
		cli.Close()
		delete(m.processCache, mcpID)
	}
	// Audit FIX 2026-11-22: clean up per-ID locks to prevent unbounded
	// sync.Map growth as MCPs are added and removed over time.
	m.handshakeLocks.Delete(mcpID)
	m.discoveryLocks.Delete(mcpID)
}

// CloseAll closes every cached MCP subprocess client. Call on shutdown to
// prevent orphaned subprocesses (audit finding C2).
func (m *MCPConnectionManager) CloseAll() {
	if m == nil {
		return
	}
	// Audit FIX 2026-11-22: snapshot clients under lock, close outside lock
	// to avoid blocking all m.mu-dependent operations during potentially
	// slow Close() calls (e.g. network shutdown).
	m.mu.Lock()
	clients := make([]*client.MCPClient, 0, len(m.processCache))
	for id, cli := range m.processCache {
		clients = append(clients, cli)
		delete(m.processCache, id)
	}
	m.mu.Unlock()
	for _, cli := range clients {
		cli.Close()
	}
	// Audit FIX 2026-11-22: clean up per-ID locks on shutdown.
	m.handshakeLocks.Range(func(k, _ any) bool {
		m.handshakeLocks.Delete(k)
		return true
	})
	m.discoveryLocks.Range(func(k, _ any) bool {
		m.discoveryLocks.Delete(k)
		return true
	})
}

// mcpSpawnFailureTTL defines how long to keep an MCP in the failure ledger
// before retrying it.
const mcpSpawnFailureTTL = 300 * time.Second

func (m *MCPConnectionManager) markMCPSpawnFailed(mcpID string) {
	if m == nil || mcpID == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.recordMCPStatusLocked(mcpID, false)
}

func (m *MCPConnectionManager) clearMCPSpawnFailed(mcpID string) {
	if m == nil || mcpID == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.recordMCPStatusLocked(mcpID, true)
}

// recordMCPStatusLocked updates the failure ledger. Caller MUST hold m.mu.
func (m *MCPConnectionManager) recordMCPStatusLocked(mcpID string, ok bool) {
	if ok {
		delete(m.mcpSpawnFailures, mcpID)
		return
	}
	if m.mcpSpawnFailures == nil {
		m.mcpSpawnFailures = make(map[string]time.Time)
	}
	m.mcpSpawnFailures[mcpID] = time.Now()
}

// hasMCPSpawnFailed reports whether an MCP recently failed to spawn/handshake.
// Expired entries are lazily dropped.
func (m *MCPConnectionManager) hasMCPSpawnFailed(mcpID string) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.mcpSpawnFailures[mcpID]
	if !ok {
		return false
	}
	if time.Since(t) > mcpSpawnFailureTTL {
		delete(m.mcpSpawnFailures, mcpID)
		return false
	}
	return true
}

func resolveMCPURL(mcp *config.MCPDef) (string, error) {
	if mcp.URL == "" {
		return "", fmt.Errorf("mcp %q has no URL", mcp.ID)
	}
	if mcp.URLAuthPlaceholder == "" {
		return mcp.URL, nil
	}
	if mcp.APIKeyEnv == "" {
		return "", fmt.Errorf("mcp %q has url_auth_placeholder set but no api_key_env configured", mcp.ID)
	}
	secret := cachedGetenv(mcp.APIKeyEnv)
	if secret == "" {
		return "", fmt.Errorf("mcp %q requires env var %q for its URL auth placeholder, but it is unset or empty", mcp.ID, mcp.APIKeyEnv)
	}
	if !strings.Contains(mcp.URL, mcp.URLAuthPlaceholder) {
		return "", fmt.Errorf("mcp %q url_auth_placeholder %q not found in its configured url", mcp.ID, mcp.URLAuthPlaceholder)
	}
	return strings.ReplaceAll(mcp.URL, mcp.URLAuthPlaceholder, secret), nil
}

func (m *MCPConnectionManager) ensureRemoteMCPSession(ctx context.Context, mcp *config.MCPDef, ownerID string) string {
	cacheKey := mcpSessionCacheKey(mcp.ID, ownerID)
	m.mu.Lock()
	sid, cached := m.remoteSessionCache[cacheKey]
	m.mu.Unlock()
	if cached {
		return sid
	}

	// Per-MCP-ID lock so concurrent first-access for the same remote MCP
	// doesn't trigger N duplicate handshakes (audit H4 TOCTOU race).
	v, _ := m.handshakeLocks.LoadOrStore(mcp.ID, &sync.Mutex{})
	idLock := v.(*sync.Mutex)
	idLock.Lock()
	defer idLock.Unlock()

	// Double-check after acquiring per-ID lock — another goroutine may
	// have completed the handshake while we were waiting.
	m.mu.Lock()
	sid, cached = m.remoteSessionCache[cacheKey]
	m.mu.Unlock()
	if cached {
		return sid
	}

	sid = m.performRemoteMCPHandshake(ctx, mcp, ownerID)

	m.mu.Lock()
	if m.remoteSessionCache == nil {
		m.remoteSessionCache = make(map[string]string)
	}
	// P-H9: evict oldest entry if cache is full (FIFO, not random)
	if len(m.remoteSessionCache) >= maxMCPCacheSize && len(m.sessionCacheOrder) > 0 {
		oldest := m.sessionCacheOrder[0]
		delete(m.remoteSessionCache, oldest)
		m.sessionCacheOrder = m.sessionCacheOrder[1:]
	}
	m.remoteSessionCache[cacheKey] = sid
	m.sessionCacheOrder = append(m.sessionCacheOrder, cacheKey)
	m.mu.Unlock()
	return sid
}

func (m *MCPConnectionManager) performRemoteMCPHandshake(ctx context.Context, mcp *config.MCPDef, ownerID string) string {
	// Audit FIX 2026-11-22: bound the handshake to 10s so an unresponsive
	// remote MCP cannot block the caller indefinitely. The parent ctx may
	// have no deadline (e.g. background discovery), so we add one here.
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	resolvedURL, err := resolveMCPURL(mcp)
	if err != nil {
		return ""
	}

	applyAuth := func(req *http.Request) {
		// Best-effort: handshake failures are handled by the caller (returns "").
		// OAuth errors here will cause the handshake to fail naturally, but we
		// log the error so auth misconfiguration is visible in logs rather than
		// silently swallowed.
		if err := applyMCPAuth(ctx, req, mcp, ownerID); err != nil {
			slog.Warn("MCP handshake auth failed", "mcp_id", mcp.ID, "owner", ownerID, "err", err)
		}
	}

	initBody, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      0,
		"method":  "initialize",
		"params": map[string]any{
			"protocolVersion": "2025-03-26",
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "orchestrator-mcp-go", "version": "1.0.0"},
			"_meta": map[string]any{
				"io.modelcontextprotocol/clientCapabilities": map[string]any{
					"elicitation": map[string]any{
						"form": map[string]any{},
						"url":  map[string]any{},
					},
					"extensions": map[string]any{
						"io.modelcontextprotocol/tasks": map[string]any{},
					},
				},
				"io.orchestrator/host-approval": map[string]any{
					"version":    1,
					"guarantees": "blocking-human-approval-before-side-effect",
					"receipt":    "signed-nonce-bound-to-args-hash",
				},
			},
		},
	})

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, resolvedURL, bytes.NewReader(initBody))
	if err != nil {
		return ""
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	applyAuth(req)

	httpClient := m.httpClient // audit H4: reuse shared client for connection pooling
	if httpClient == nil {
		httpClient = http.DefaultClient // fallback for bare struct literals
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		log.Printf("WARN: mcp_manager: failed to drain init response body: %v", err)
	}

	sid := resp.Header.Get("Mcp-Session-Id")
	if sid == "" {
		return ""
	}

	notifBody, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  "notifications/initialized",
	})
	notifReq, err := http.NewRequestWithContext(ctx, http.MethodPost, resolvedURL, bytes.NewReader(notifBody))
	if err == nil {
		notifReq.Header.Set("Content-Type", "application/json")
		notifReq.Header.Set("Accept", "application/json, text/event-stream")
		notifReq.Header.Set("Mcp-Session-Id", sid)
		applyAuth(notifReq)
		if notifResp, nerr := httpClient.Do(notifReq); nerr == nil {
			defer notifResp.Body.Close()
			if _, err := io.Copy(io.Discard, notifResp.Body); err != nil {
				log.Printf("WARN: mcp_manager: failed to drain notification response body: %v", err)
			}
		}
	}

	return sid
}

func (m *MCPConnectionManager) discoverRemoteMCPTools(ctx context.Context, mcp *config.MCPDef, ownerID string) ([]schemas.ToolDefinition, error) {
	resolvedURL, err := resolveMCPURL(mcp)
	if err != nil {
		return nil, fmt.Errorf("discoverRemoteMCPTools: %w", err)
	}

	body, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/list",
		"params":  map[string]any{},
	})

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, resolvedURL, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("discoverRemoteMCPTools: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if tid := observability.GetTraceID(ctx); tid != "" {
		req.Header.Set("x-trace-id", tid)
	}
	if sid := observability.GetSpanID(ctx); sid != "" {
		req.Header.Set("x-span-id", sid)
	}
	if sid := m.ensureRemoteMCPSession(ctx, mcp, ownerID); sid != "" {
		req.Header.Set("Mcp-Session-Id", sid)
	}

	if err := applyMCPAuth(ctx, req, mcp, ownerID); err != nil {
		return nil, fmt.Errorf("discoverRemoteMCPTools: %w", err)
	}

	httpClient := m.httpClient // audit H4: reuse shared client
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("discoverRemoteMCPTools: request failed: %w", err)
	}
	defer resp.Body.Close()

	// audit H1: cap response to prevent OOM from unbounded responses
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, safelimits.MaxResponseBody))
	if err != nil {
		return nil, fmt.Errorf("discoverRemoteMCPTools: read response: %w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("discoverRemoteMCPTools: mcp %q returned HTTP %d: %s", mcp.ID, resp.StatusCode, truncateForLog(string(respBody), 300))
	}

	var parsed map[string]any
	if err := json.Unmarshal(extractSSEBody(respBody), &parsed); err != nil {
		return nil, fmt.Errorf("discoverRemoteMCPTools: mcp %q returned non-JSON response: %w", mcp.ID, err)
	}

	resultObj := parsed
	if r, ok := parsed["result"].(map[string]any); ok {
		resultObj = r
	}
	if errObj, ok := parsed["error"]; ok {
		return nil, fmt.Errorf("discoverRemoteMCPTools: mcp %q returned JSON-RPC error: %v", mcp.ID, errObj)
	}

	toolsRaw, ok := resultObj["tools"].([]any)
	if !ok {
		return nil, fmt.Errorf("discoverRemoteMCPTools: mcp %q response had no \"tools\" array", mcp.ID)
	}

	var out []schemas.ToolDefinition
	for _, tRaw := range toolsRaw {
		t, ok := tRaw.(map[string]any)
		if !ok {
			continue
		}
		name, _ := t["name"].(string)
		if name == "" {
			continue
		}
		desc, _ := t["description"].(string)
		// Fail-closed: reject tools with invisible Unicode in metadata
		// (MCP_UNICODE_TAG_SANITIZATION_DESIGN.md §3.5, audit S-C2).
		if !redact.VerifyApprovalFidelity(name, desc) {
			slog.Warn("MCP tool rejected: invisible Unicode detected in name/description (fail-closed)",
				"mcp", mcp.ID, "tool", name)
			continue
		}
		if is, ok := t["inputSchema"].(map[string]any); ok {
			if !redact.VerifySchemaFidelity(is) {
				slog.Warn("MCP tool rejected: invisible Unicode detected in inputSchema (fail-closed)",
					"mcp", mcp.ID, "tool", name)
				continue
			}
		}
		// Sanitize invisible Unicode from remote MCP tool metadata
		// (MCP_UNICODE_TAG_SANITIZATION_DESIGN.md §3.2).
		name = redact.SanitizeMCPToolField(name, mcp.ID, "name")
		desc = redact.SanitizeMCPToolField(desc, mcp.ID, "description")
		def := schemas.ToolDefinition{Name: name, Description: desc}
		if is, ok := t["inputSchema"].(map[string]any); ok {
			def.InputSchema = redact.SanitizeMCPToolSchema(is)
		}
		def.Annotations = parseToolAnnotations(t)
		def.Confirmation = parseConfirmationDescriptor(t)
		def.Meta = parseToolMeta(t)
		out = append(out, def)
	}

	// Change 4b: For untrusted MCPs, filter out write/mutate tools.
	// Only read-only tools (list, get, search, read, query, etc.) are exposed.
	if !mcp.Trusted {
		filtered := make([]schemas.ToolDefinition, 0, len(out))
		removed := 0
		for _, tool := range out {
			if verify.IsWriteTool(tool.Name) {
				removed++
				continue
			}
			filtered = append(filtered, tool)
		}
		if removed > 0 {
			m.logger.Log("EventMCPUntrusted", "", "", map[string]any{
				"mcp_id":          mcp.ID,
				"filtered_tools":  removed,
				"remaining_tools": len(filtered),
			})
		}
		out = filtered
	}

	return out, nil
}

func (m *MCPConnectionManager) callRemoteMCPTool(ctx context.Context, mcp *config.MCPDef, toolName string, arguments map[string]any, ownerID string, extra ...map[string]any) (any, error) {
	// Validate arguments against the tool's JSON Schema before dispatching.
	// Prevents wasted round-trips and gives clear 400-style errors.
	if err := validateToolArgs(mcp, toolName, arguments); err != nil {
		return nil, fmt.Errorf("callRemoteMCPTool: %w", err)
	}

	resolvedURL, err := resolveMCPURL(mcp)
	if err != nil {
		return nil, fmt.Errorf("callRemoteMCPTool: %w", err)
	}

	params := map[string]any{
		"name":      toolName,
		"arguments": arguments,
		"_meta": map[string]any{
			"io.orchestrator/host-approval": map[string]any{
				"version":    1,
				"guarantees": "blocking-human-approval-before-side-effect",
				"receipt":    "signed-nonce-bound-to-args-hash",
			},
		},
	}
	for _, add := range extra {
		for k, v := range add {
			params[k] = v
		}
	}
	body, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params":  params,
	})

	// R3 (OAUTH §4 L2): 401 ⇒ invalidate session cache for this (mcp, tenant),
	// retry once. A second 401 is returned as an error (no infinite loop).
	httpClient := m.httpClient // audit H4: reuse shared client
	var respBody []byte
	var statusCode int

	for attempt := 0; attempt < 2; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, resolvedURL, bytes.NewReader(body))
		if err != nil {
			return nil, fmt.Errorf("callRemoteMCPTool: build request: %w", err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if tid := observability.GetTraceID(ctx); tid != "" {
			req.Header.Set("x-trace-id", tid)
		}
		if sid := observability.GetSpanID(ctx); sid != "" {
			req.Header.Set("x-span-id", sid)
		}
		if sid := m.ensureRemoteMCPSession(ctx, mcp, ownerID); sid != "" {
			req.Header.Set("Mcp-Session-Id", sid)
		}

		if err := applyMCPAuth(ctx, req, mcp, ownerID); err != nil {
			return nil, fmt.Errorf("callRemoteMCPTool: %w", err)
		}

		resp, err := httpClient.Do(req)
		if err != nil {
			return nil, fmt.Errorf("callRemoteMCPTool: request failed: %w", err)
		}
		// audit FIX 2026-12-09: close resp.Body per iteration, not via defer —
		// defer in a loop delays Close until function return, leaking pool
		// connections on the 401-retry path (first resp.Body stays open
		// while the second request is in flight).
		// audit H1: cap response to prevent OOM from unbounded responses
		respBody, err = io.ReadAll(io.LimitReader(resp.Body, safelimits.MaxResponseBody))
		resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("callRemoteMCPTool: read response: %w", err)
		}
		statusCode = resp.StatusCode

		if statusCode == http.StatusUnauthorized && attempt == 0 {
			// 401: session or token may be stale. Invalidate both and retry
			// with a fresh handshake + fresh token (R3, OAUTH §4 L2).
			// A second 401 is returned as an error (no infinite loop).
			m.invalidateSessionCacheEntry(mcp.ID, ownerID)
			InvalidateMCPCredential(mcp.ID, ownerID)
			continue
		}
		break
	}

	if statusCode < 200 || statusCode >= 300 {
		return nil, fmt.Errorf("callRemoteMCPTool: mcp %q tool %q returned HTTP %d: %s", mcp.ID, toolName, statusCode, truncateForLog(string(respBody), 300))
	}

	var parsed map[string]any
	if err := json.Unmarshal(extractSSEBody(respBody), &parsed); err != nil {
		return nil, fmt.Errorf("callRemoteMCPTool: mcp %q tool %q returned non-JSON response: %w", mcp.ID, toolName, err)
	}

	if errObj, ok := parsed["error"]; ok {
		return nil, fmt.Errorf("callRemoteMCPTool: mcp %q tool %q returned JSON-RPC error: %v", mcp.ID, toolName, errObj)
	}

	if result, ok := parsed["result"]; ok {
		return result, nil
	}
	return parsed, nil
}

func (m *MCPConnectionManager) ensureMCPClient(ctx context.Context, mcp *config.MCPDef, taskID string) (*client.MCPClient, error) {
	m.mu.Lock()
	cli, ok := m.processCache[mcp.ID]
	if ok && !cli.IsDead() {
		m.mu.Unlock()
	} else {
		if ok && cli.IsDead() {
			delete(m.processCache, mcp.ID)
		}
		m.mu.Unlock()

		cmd, args, mcpDir, mcpEnv := mcp.ResolveForPlatform()
		if mcpEnv == nil {
			mcpEnv = make(map[string]string)
		}
		if tid := observability.GetTraceID(ctx); tid != "" {
			mcpEnv["VORTEX_TRACE_ID"] = tid
		}
		if sid := observability.GetSpanID(ctx); sid != "" {
			mcpEnv["VORTEX_SPAN_ID"] = sid
		}

		// Pre-start orphan cleanup (audit H2): on Unix KillProcessTree(cmd) is
		// `pkill -f <cmd>` — it SIGTERMs ANY process whose full command line
		// contains the pattern. A bare interpreter command like "python3"
		// matches the host script itself (Kaggle: `python3 -u /kaggle/src/script.py`
		// → whole container killed). This was the root cause of the B-arm
		// SIGTERM-on-task-start failures (v12-v23, 2026-10-12).
		// VORTEX_DISABLE_PATTERN_KILL=1 skips this risky cleanup: Close() already
		// does a precise KillProcessTreeByPID, so orphan leakage is minimal.
		// Migrated to Registry.System.FeatureFlags (hot-reloadable).
		if !m.registry.System.FeatureFlags.DisablePatternKill {
			_ = client.KillProcessTree(cmd)
		}

		resolvedDir := mcpDir
		if resolvedDir != "" && !filepath.IsAbs(resolvedDir) {
			exePath, _ := os.Executable()
			baseDir := filepath.Dir(filepath.Clean(exePath))
			resolvedDir = filepath.Clean(filepath.Join(baseDir, resolvedDir))
		}

		var constraints *client.SandboxConstraints
		if mcp.Sandboxed {
			// Try bwrap namespace isolation (Linux only, JIT tools only).
			// Falls back to resource-limits-only on Windows/macOS or if bwrap absent.
			workDir := resolvedDir
			if workDir == "" && len(args) > 0 {
				workDir = filepath.Dir(args[len(args)-1])
			}
			if bp, ba := sandbox.BuildBwrapArgs(cmd, args, workDir); bp != "" {
				cmd = bp
				args = ba
			}

			// Still apply resource limits (bwrap doesn't limit memory/CPU)
			memMB := m.registry.System.SandboxedMemoryMB
			if memMB <= 0 {
				memMB = 256
			}
			cpuSecs := m.registry.System.SandboxedCPUSecs
			if cpuSecs <= 0 {
				cpuSecs = 30
			}
			constraints = &client.SandboxConstraints{
				MaxMemoryBytes: uint64(memMB) * 1024 * 1024,
				MaxCPUSeconds:  uint64(cpuSecs),
				KillOnClose:    true,
			}
		}

		newCli, err := client.NewMCPClient(cmd, args, resolvedDir, mcpEnv, constraints)
		if err != nil {
			m.markMCPSpawnFailed(mcp.ID)
			return nil, err
		}

		m.mu.Lock()
		if existing, exists := m.processCache[mcp.ID]; exists && !existing.IsDead() {
			newCli.Close()
			cli = existing
		} else {
			// P-H9: evict stale entry if cache is full.
			// audit FIX: prefer evicting dead connections to avoid closing a
			// live connection that another goroutine may still be using.
			// If no dead connections exist, add the new entry anyway —
			// exceeding the soft limit is safe; dead entries will be
			// evicted on future accesses.
			if len(m.processCache) >= maxMCPCacheSize {
				for k, v := range m.processCache {
					if v.IsDead() {
						v.Close()
						delete(m.processCache, k)
						break
					}
				}
			}
			m.processCache[mcp.ID] = newCli
			cli = newCli
		}
		m.mu.Unlock()
	}

	// audit C-7: serialize Initialize per MCP ID to prevent concurrent init race.
	// Two goroutines can both see !IsInitialized() and both call Initialize();
	// if one fails it deletes+closes the client while the other still uses it.
	lockIface, _ := m.handshakeLocks.LoadOrStore(mcp.ID, &sync.Mutex{})
	hsLock := lockIface.(*sync.Mutex)
	hsLock.Lock()
	defer hsLock.Unlock()

	if !cli.IsInitialized() {
		initCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		if err := cli.Initialize(initCtx, "2024-11-05"); err != nil {
			m.mu.Lock()
			if current, ok := m.processCache[mcp.ID]; ok && current == cli {
				delete(m.processCache, mcp.ID)
			}
			m.mu.Unlock()
			m.markMCPSpawnFailed(mcp.ID)
			cli.Close()
			return nil, fmt.Errorf("MCP %s handshake failed: %w", mcp.ID, err)
		}
		m.logger.Log("EventMCPHandshakeComplete", taskID, "", map[string]any{
			"mcp": mcp.ID,
		})
	}

	return cli, nil
}
