package core

import "github.com/daybeam/vortex/core/sieve"

// The read-result cache and the egress pass have exactly one correct order, and
// getting it wrong is invisible: the first read looks fine, and the second one —
// served from the cache — silently skips both redaction and the untrusted-data
// marker. That is audit S1 (2026-12-22), which lived in two separate MCP branches
// in spawner_tool_exec.go.
//
// Ordering inside this function is therefore the contract, not a detail:
// redactAndMarkUntrusted first, cache second. The call sites must never Put()
// themselves.

// finishToolRead applies the egress pass to a fresh read-tool result and stores
// the RESULT — redacted and marker-wrapped — in the read cache.
//
// Owner scoping: redaction is owner-scoped, and the cache key is not, so a cached
// entry may be served to a different owner. Storing the redacted form means the
// worst case is over-redaction, never a leak; the cache-hit path in
// spawner_tool_exec.go re-runs the egress pass for the hitting owner on top.
func (s *Spawner) finishToolRead(mcpID, tool string, args map[string]any, md, ownerID string) string {
	md = redactAndMarkUntrusted(md, ownerID)
	if s.domainReadCache != nil && sieve.IsReadTool(tool) && !sieve.IsPollerTool(tool) {
		s.domainReadCache.Put(mcpID, tool, args, md)
	}
	return md
}
