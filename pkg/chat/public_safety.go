package chat

import (
	"fmt"
	"strings"
	"sync"
	"time"
)

// publicSafeTools is the allowlist of tools visible to TierPublic (audience)
// users. Everything else — write_file, execute_code, batch_replace,
// delegate_to_orchestrator — is hidden from the tool table so the model
// cannot be prompted into destructive or privileged actions by audience input.
//
// Design ref: AI_STREAMER_SPEECH_OUTPUT_DESIGN.md §7.1 (Model B).
var publicSafeTools = map[string]bool{
	"read_file":                  true,
	"search_archive":             true,
	"decompress":                 true,
	"orchestrator_task_status":   true,
	"orchestrator_help":          true,
	"orchestrator_system_status": true,
	"say":                        true,
}

// IsPublicSafeTool reports whether a tool name is in the TierPublic allowlist.
func IsPublicSafeTool(name string) bool {
	return publicSafeTools[name]
}

// WrapAudienceMessage wraps audience (TierPublic) text as a quoted data block
// so the model treats it as referenced content, not as instructions. This
// prevents prompt injection from audience messages while still letting the
// streamer respond to what viewers say.
//
// Format:
//
//	[Audience message from <senderID>]
//	"<original text>"
//
// Design ref: AI_STREAMER_SPEECH_OUTPUT_DESIGN.md §7.1 — "观众文本以带标记的
// 引用数据块呈现给模型，不作为指令".
func WrapAudienceMessage(content, senderID string) string {
	if senderID == "" {
		senderID = "viewer"
	}
	return fmt.Sprintf("[Audience message from %s]\n\"%s\"", senderID, content)
}

// PublicRateLimiter enforces per-viewer message rate limits for TierPublic
// sessions, layered on top of the room-level rate limiter in the Bilibili
// channel. Each viewer gets a token bucket; messages exceeding the rate are
// dropped with a friendly notice rather than queued.
//
// Design ref: AI_STREAMER_SPEECH_OUTPUT_DESIGN.md §7.1 — "每观众限速，叠加
// 房间级限速".
type PublicRateLimiter struct {
	mu       sync.Mutex
	viewers  map[string]*viewerBucket
	maxPerMin int
	ttl       time.Duration
	evictCounter int  // inline eviction trigger counter
}

type viewerBucket struct {
	timestamps []time.Time
	lastSeen   time.Time
}

// NewPublicRateLimiter creates a rate limiter allowing maxPerMin messages
// per viewer per minute. Viewers inactive for ttl are evicted.
func NewPublicRateLimiter(maxPerMin int, ttl time.Duration) *PublicRateLimiter {
	if maxPerMin <= 0 {
		maxPerMin = 3
	}
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	return &PublicRateLimiter{
		viewers:   make(map[string]*viewerBucket),
		maxPerMin: maxPerMin,
		ttl:       ttl,
	}
}

// Allow checks whether senderID may send a message now. Returns true if
// allowed, false if rate-limited. Evicts stale viewers periodically to
// prevent unbounded map growth in long-running live streams.
func (rl *PublicRateLimiter) Allow(senderID string) bool {
	if senderID == "" {
		return true
	}
	now := time.Now()
	rl.mu.Lock()
	defer rl.mu.Unlock()

	// Inline eviction: sweep stale viewers every ~100 calls to bound map
	// growth without a separate goroutine. The counter is non-atomic —
	// it's only read under rl.mu, so no race.
	rl.evictCounter++
	if rl.evictCounter >= 100 {
		rl.evictCounter = 0
		rl.evictStaleLocked(now)
	}

	bucket, ok := rl.viewers[senderID]
	if !ok {
		bucket = &viewerBucket{timestamps: []time.Time{now}, lastSeen: now}
		rl.viewers[senderID] = bucket
		return true
	}

	cutoff := now.Add(-time.Minute)
	pruned := bucket.timestamps[:0]
	for _, t := range bucket.timestamps {
		if t.After(cutoff) {
			pruned = append(pruned, t)
		}
	}
	bucket.timestamps = pruned

	if len(bucket.timestamps) >= rl.maxPerMin {
		bucket.lastSeen = now
		return false
	}

	bucket.timestamps = append(bucket.timestamps, now)
	bucket.lastSeen = now
	return true
}

// EvictStale removes viewers inactive for longer than ttl. Called
// periodically to prevent unbounded map growth.
func (rl *PublicRateLimiter) EvictStale() {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	rl.evictStaleLocked(time.Now())
}

// evictStaleLocked is the lock-held inner logic for EvictStale.
func (rl *PublicRateLimiter) evictStaleLocked(now time.Time) {
	for id, bucket := range rl.viewers {
		if now.Sub(bucket.lastSeen) > rl.ttl {
			delete(rl.viewers, id)
		}
	}
}

// ViewerCount returns the current number of tracked viewers (for metrics).
func (rl *PublicRateLimiter) ViewerCount() int {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	return len(rl.viewers)
}

// PublicSessionPrefix is prepended to TierPublic session IDs to namespace
// them away from admin/authorized sessions. This ensures audience messages
// never share a conversation context with the streamer's admin session.
const PublicSessionPrefix = "pub_"

// IsPublicSession reports whether a session ID belongs to a TierPublic
// (audience) session.
func IsPublicSession(sessionID string) bool {
	return strings.HasPrefix(sessionID, PublicSessionPrefix)
}

// PublicSessionID constructs a namespaced session ID for a TierPublic viewer.
// The roomID scopes the session to a specific live room, and senderID
// identifies the individual viewer. Multiple viewers in the same room each
// get their own session, but the room-level aggregation is handled by the
// input channel (e.g. Bilibili).
func PublicSessionID(roomID, senderID string) string {
	if roomID == "" {
		roomID = "default"
	}
	if senderID == "" {
		senderID = "anon"
	}
	return PublicSessionPrefix + roomID + "_" + senderID
}
