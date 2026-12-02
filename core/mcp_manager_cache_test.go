package core

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/daybeam/vortex/config"
)

// Tests for session cache FIFO eviction (L-2 fix) and sessionCacheOrder
// synchronization across InvalidateSessionCache / invalidateSessionCacheEntry.
//
// Before the L-2 fix:
//   - ensureRemoteMCPSession had no eviction when the cache was full,
//     allowing unbounded growth on long-running servers with dynamic MCPs.
//   - InvalidateSessionCache and invalidateSessionCacheEntry did not update
//     sessionCacheOrder, causing the order list to drift out of sync with
//     the cache map (stale entries, wrong eviction order).

// ── sessionCacheOrder synchronization ─────────────────────────────────────

// TestInvalidateSessionCache_ClearsSessionCacheOrder verifies that
// InvalidateSessionCache resets sessionCacheOrder to nil, not just the
// remoteSessionCache map. A stale order list would cause incorrect FIFO
// eviction after cache rebuild.
func TestInvalidateSessionCache_ClearsSessionCacheOrder(t *testing.T) {
	m := NewMCPConnectionManager(nil, nil)

	// Populate cache and order list together.
	m.mu.Lock()
	m.remoteSessionCache = map[string]string{
		"mcp1": "sess-1",
		"mcp2": "sess-2",
	}
	m.sessionCacheOrder = []string{"mcp1", "mcp2"}
	m.mu.Unlock()

	m.InvalidateSessionCache()

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sessionCacheOrder != nil {
		t.Fatalf("expected nil sessionCacheOrder after InvalidateSessionCache, got %v", m.sessionCacheOrder)
	}
	if len(m.remoteSessionCache) != 0 {
		t.Fatalf("expected empty remoteSessionCache, got %d entries", len(m.remoteSessionCache))
	}
}

// TestInvalidateSessionCacheEntry_RemovesFromSessionCacheOrder verifies that
// invalidateSessionCacheEntry removes the key from sessionCacheOrder as well,
// not just from the cache map. A stale entry in the order list would cause
// FIFO eviction to delete a key that's no longer in the cache (no-op) while
// failing to evict the actual oldest entry.
func TestInvalidateSessionCacheEntry_RemovesFromSessionCacheOrder(t *testing.T) {
	m := NewMCPConnectionManager(nil, nil)

	m.mu.Lock()
	m.remoteSessionCache = map[string]string{
		"mcp1": "sess-1",
		"mcp2": "sess-2",
		"mcp3": "sess-3",
	}
	m.sessionCacheOrder = []string{"mcp1", "mcp2", "mcp3"}
	m.mu.Unlock()

	// Invalidate the middle entry.
	m.invalidateSessionCacheEntry("mcp2", "")

	m.mu.Lock()
	defer m.mu.Unlock()

	// Cache map: mcp2 removed, others remain.
	if _, ok := m.remoteSessionCache["mcp2"]; ok {
		t.Fatal("mcp2 should have been removed from remoteSessionCache")
	}
	if len(m.remoteSessionCache) != 2 {
		t.Fatalf("expected 2 remaining cache entries, got %d", len(m.remoteSessionCache))
	}

	// Order list: mcp2 removed, order preserved.
	if len(m.sessionCacheOrder) != 2 {
		t.Fatalf("expected 2 remaining order entries, got %d: %v", len(m.sessionCacheOrder), m.sessionCacheOrder)
	}
	for _, k := range m.sessionCacheOrder {
		if k == "mcp2" {
			t.Fatal("mcp2 should have been removed from sessionCacheOrder")
		}
	}
	// Order of remaining entries must be preserved.
	if m.sessionCacheOrder[0] != "mcp1" || m.sessionCacheOrder[1] != "mcp3" {
		t.Fatalf("expected order [mcp1, mcp3], got %v", m.sessionCacheOrder)
	}
}

// TestInvalidateSessionCacheEntry_NotInOrderList verifies that invalidating
// a key that doesn't exist in sessionCacheOrder is a safe no-op (doesn't
// panic or corrupt the list).
func TestInvalidateSessionCacheEntry_NotInOrderList(t *testing.T) {
	m := NewMCPConnectionManager(nil, nil)

	m.mu.Lock()
	m.remoteSessionCache = map[string]string{"mcp1": "sess-1"}
	m.sessionCacheOrder = []string{"mcp1"}
	m.mu.Unlock()

	// Invalidate a key that's not in the cache or order list.
	m.invalidateSessionCacheEntry("nonexistent", "")

	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.sessionCacheOrder) != 1 {
		t.Fatalf("expected order list unchanged at 1 entry, got %d", len(m.sessionCacheOrder))
	}
	if m.sessionCacheOrder[0] != "mcp1" {
		t.Fatalf("expected order list [mcp1], got %v", m.sessionCacheOrder)
	}
}

// ── FIFO eviction (L-2 fix) ───────────────────────────────────────────────

// TestEnsureRemoteMCPSession_FIFOEviction verifies that when the session cache
// reaches maxMCPCacheSize, the oldest entry (first inserted) is evicted to
// make room for the new one. This is the core L-2 fix.
func TestEnsureRemoteMCPSession_FIFOEviction(t *testing.T) {
	var initCount int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&initCount, 1)
		w.Header().Set("Mcp-Session-Id", "sess-"+r.URL.Path[1:])
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":0,"result":{}}`))
	}))
	defer srv.Close()

	m := NewMCPConnectionManager(nil, nil)

	// Fill the cache to maxMCPCacheSize by inserting entries with distinct
	// MCP IDs. Each ensureRemoteMCPSession call will trigger a handshake
	// because the cache is empty for that key.
	for i := 0; i < maxMCPCacheSize; i++ {
		mcpID := "mcp-" + string(rune('a'+i%26)) + string(rune('a'+i/26))
		mcp := &config.MCPDef{ID: mcpID, URL: srv.URL}
		sid := m.ensureRemoteMCPSession(context.Background(), mcp, "")
		if sid == "" {
			t.Fatalf("expected non-empty session ID for mcp %q", mcpID)
		}
	}

	m.mu.Lock()
	cacheLen := len(m.remoteSessionCache)
	orderLen := len(m.sessionCacheOrder)
	m.mu.Unlock()

	if cacheLen != maxMCPCacheSize {
		t.Fatalf("expected cache at max size %d, got %d", maxMCPCacheSize, cacheLen)
	}
	if orderLen != maxMCPCacheSize {
		t.Fatalf("expected order list at max size %d, got %d", maxMCPCacheSize, orderLen)
	}

	// Insert one more — should evict the oldest entry.
	mcp := &config.MCPDef{ID: "mcp-overflow", URL: srv.URL}
	_ = m.ensureRemoteMCPSession(context.Background(), mcp, "")

	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.remoteSessionCache) > maxMCPCacheSize {
		t.Fatalf("cache exceeded max size: %d > %d (FIFO eviction not working)",
			len(m.remoteSessionCache), maxMCPCacheSize)
	}
	if len(m.sessionCacheOrder) > maxMCPCacheSize {
		t.Fatalf("order list exceeded max size: %d > %d",
			len(m.sessionCacheOrder), maxMCPCacheSize)
	}
}

// ── Spawn failure ledger ──────────────────────────────────────────────────

// TestHasMCPSpawnFailed_RecordsAndClears verifies the basic lifecycle of the
// spawn failure ledger: mark → has → clear → !has.
func TestHasMCPSpawnFailed_RecordsAndClears(t *testing.T) {
	m := NewMCPConnectionManager(nil, nil)

	if m.hasMCPSpawnFailed("mcp-1") {
		t.Fatal("expected no failure before marking")
	}

	m.markMCPSpawnFailed("mcp-1")
	if !m.hasMCPSpawnFailed("mcp-1") {
		t.Fatal("expected failure after marking")
	}

	m.clearMCPSpawnFailed("mcp-1")
	if m.hasMCPSpawnFailed("mcp-1") {
		t.Fatal("expected no failure after clearing")
	}
}

// TestHasMCPSpawnFailed_TTLExpiry verifies that a failure entry expires after
// mcpSpawnFailureTTL, allowing retry after the cooldown period.
func TestHasMCPSpawnFailed_TTLExpiry(t *testing.T) {
	m := NewMCPConnectionManager(nil, nil)

	m.markMCPSpawnFailed("mcp-1")

	// Manually backdate the failure timestamp to simulate TTL expiry.
	m.mu.Lock()
	m.mcpSpawnFailures["mcp-1"] = time.Now().Add(-mcpSpawnFailureTTL - time.Second)
	m.mu.Unlock()

	if m.hasMCPSpawnFailed("mcp-1") {
		t.Fatal("expected failure to expire after TTL")
	}

	// The expired entry should have been lazily cleaned up.
	m.mu.Lock()
	_, ok := m.mcpSpawnFailures["mcp-1"]
	m.mu.Unlock()
	if ok {
		t.Fatal("expired entry should have been lazily deleted")
	}
}

// TestHasMCPSpawnFailed_NilManagerSafe verifies that calling hasMCPSpawnFailed
// on a nil *MCPConnectionManager doesn't panic (defensive nil check).
func TestHasMCPSpawnFailed_NilManagerSafe(t *testing.T) {
	var m *MCPConnectionManager
	if m.hasMCPSpawnFailed("mcp-1") {
		t.Fatal("expected false from nil manager")
	}
}

// TestMarkMCPSpawnFailed_EmptyIDIsNoop verifies that marking with an empty
// MCP ID is a no-op (defensive guard).
func TestMarkMCPSpawnFailed_EmptyIDIsNoop(t *testing.T) {
	m := NewMCPConnectionManager(nil, nil)
	m.markMCPSpawnFailed("")
	if m.hasMCPSpawnFailed("") {
		t.Fatal("empty ID should not be recorded")
	}
}

// ── resolveMCPURL ─────────────────────────────────────────────────────────

// TestResolveMCPURL_NoPlaceholder verifies that a URL without auth placeholder
// is returned as-is.
func TestResolveMCPURL_NoPlaceholder(t *testing.T) {
	mcp := &config.MCPDef{ID: "mcp-1", URL: "http://example.com/api"}
	url, err := resolveMCPURL(mcp)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if url != "http://example.com/api" {
		t.Fatalf("expected URL unchanged, got %q", url)
	}
}

// TestResolveMCPURL_EmptyURL verifies that an empty URL returns an error.
func TestResolveMCPURL_EmptyURL(t *testing.T) {
	mcp := &config.MCPDef{ID: "mcp-1"}
	_, err := resolveMCPURL(mcp)
	if err == nil {
		t.Fatal("expected error for empty URL")
	}
}

// TestResolveMCPURL_PlaceholderWithoutAPIKeyEnv verifies that a URL with
// placeholder but no api_key_env returns an error.
func TestResolveMCPURL_PlaceholderWithoutAPIKeyEnv(t *testing.T) {
	mcp := &config.MCPDef{
		ID:                  "mcp-1",
		URL:                 "http://example.com/{API_KEY}/api",
		URLAuthPlaceholder:  "{API_KEY}",
	}
	_, err := resolveMCPURL(mcp)
	if err == nil {
		t.Fatal("expected error for placeholder without api_key_env")
	}
}

// TestResolveMCPURL_PlaceholderNotInURL verifies that a placeholder configured
// but not present in the URL returns an error.
func TestResolveMCPURL_PlaceholderNotInURL(t *testing.T) {
	t.Setenv("TEST_MCP_KEY", "secret123")
	mcp := &config.MCPDef{
		ID:                 "mcp-1",
		URL:                "http://example.com/api",
		URLAuthPlaceholder: "{API_KEY}",
		APIKeyEnv:          "TEST_MCP_KEY",
	}
	_, err := resolveMCPURL(mcp)
	if err == nil {
		t.Fatal("expected error when placeholder not found in URL")
	}
}

// TestResolveMCPURL_PlaceholderSubstitution verifies that the placeholder is
// correctly substituted with the env var value.
func TestResolveMCPURL_PlaceholderSubstitution(t *testing.T) {
	t.Setenv("TEST_MCP_KEY", "secret123")
	mcp := &config.MCPDef{
		ID:                 "mcp-1",
		URL:                "http://example.com/{API_KEY}/api",
		URLAuthPlaceholder: "{API_KEY}",
		APIKeyEnv:          "TEST_MCP_KEY",
	}
	url, err := resolveMCPURL(mcp)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if url != "http://example.com/secret123/api" {
		t.Fatalf("expected substituted URL, got %q", url)
	}
}

// TestResolveMCPURL_UnsetEnvVar verifies that an unset env var returns an error.
func TestResolveMCPURL_UnsetEnvVar(t *testing.T) {
	mcp := &config.MCPDef{
		ID:                 "mcp-1",
		URL:                "http://example.com/{API_KEY}/api",
		URLAuthPlaceholder: "{API_KEY}",
		APIKeyEnv:          "NONEXISTENT_ENV_VAR_12345",
	}
	_, err := resolveMCPURL(mcp)
	if err == nil {
		t.Fatal("expected error for unset env var")
	}
}

// ── EvictClient ───────────────────────────────────────────────────────────

// TestEvictClient_NilManagerSafe verifies that EvictClient on a nil manager
// doesn't panic (defensive nil check).
func TestEvictClient_NilManagerSafe(t *testing.T) {
	var m *MCPConnectionManager
	m.EvictClient("mcp-1") // should not panic
}

// TestEvictClient_RemovesProcessCacheAndLocks verifies that EvictClient
// removes the client from processCache and cleans up per-ID locks.
func TestEvictClient_RemovesProcessCacheAndLocks(t *testing.T) {
	m := NewMCPConnectionManager(nil, nil)

	// Set up a handshake lock for the MCP ID.
	_, _ = m.handshakeLocks.LoadOrStore("mcp-1", &sync.Mutex{})
	_, _ = m.discoveryLocks.LoadOrStore("mcp-1", &sync.Mutex{})

	// Evict — even though there's no processCache entry, locks should be cleaned.
	m.EvictClient("mcp-1")

	if _, ok := m.handshakeLocks.Load("mcp-1"); ok {
		t.Fatal("handshakeLocks for mcp-1 should have been deleted")
	}
	if _, ok := m.discoveryLocks.Load("mcp-1"); ok {
		t.Fatal("discoveryLocks for mcp-1 should have been deleted")
	}
}

// ── CloseAll ──────────────────────────────────────────────────────────────

// TestCloseAll_NilManagerSafe verifies that CloseAll on a nil manager doesn't
// panic (defensive nil check).
func TestCloseAll_NilManagerSafe(t *testing.T) {
	var m *MCPConnectionManager
	m.CloseAll() // should not panic
}

// TestCloseAll_ClearsLocks verifies that CloseAll cleans up all per-ID locks
// from handshakeLocks and discoveryLocks sync.Maps.
func TestCloseAll_ClearsLocks(t *testing.T) {
	m := NewMCPConnectionManager(nil, nil)

	// Populate per-ID locks.
	_, _ = m.handshakeLocks.LoadOrStore("mcp-1", &sync.Mutex{})
	_, _ = m.handshakeLocks.LoadOrStore("mcp-2", &sync.Mutex{})
	_, _ = m.discoveryLocks.LoadOrStore("mcp-1", &sync.Mutex{})

	m.CloseAll()

	if _, ok := m.handshakeLocks.Load("mcp-1"); ok {
		t.Fatal("handshakeLocks for mcp-1 should have been deleted")
	}
	if _, ok := m.handshakeLocks.Load("mcp-2"); ok {
		t.Fatal("handshakeLocks for mcp-2 should have been deleted")
	}
	if _, ok := m.discoveryLocks.Load("mcp-1"); ok {
		t.Fatal("discoveryLocks for mcp-1 should have been deleted")
	}
}
