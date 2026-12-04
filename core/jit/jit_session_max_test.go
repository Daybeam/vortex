package jit

import (
	"strings"
	"testing"
)

// H4 regression: GetOrCreateSession must reject new sessions when maxSessions
// is reached, returning a clear error instead of allowing unbounded growth.
func TestJITSessionManager_MaxSessionsEnforced(t *testing.T) {
	m := &JITSessionManager{
		sessions:   make(map[string]*JITSession),
		maxSessions: 2,
		stopCh:     make(chan struct{}),
	}

	// Fill to capacity with placeholder entries (no real subprocess needed —
	// the count check happens before spawn).
	m.sessions["s1"] = &JITSession{ID: "s1"}
	m.sessions["s2"] = &JITSession{ID: "s2"}

	_, err := m.GetOrCreateSession("s3", "python", 0)
	if err == nil {
		t.Fatal("expected error when max sessions reached")
	}
	if !strings.Contains(err.Error(), "max sessions") {
		t.Fatalf("expected 'max sessions' in error, got: %v", err)
	}
}

// H4 regression: maxSessions default should be 16 (not 0 which would block all).
func TestJITSessionManager_DefaultMaxSessions(t *testing.T) {
	m := NewJITSessionManager(nil, "/tmp")
	if m.maxSessions != 16 {
		t.Fatalf("expected default maxSessions=16, got %d", m.maxSessions)
	}
}
