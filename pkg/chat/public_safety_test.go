package chat

import (
	"testing"
	"time"
)

func TestIsPublicSafeTool(t *testing.T) {
	safe := []string{
		"read_file", "search_archive", "decompress",
		"orchestrator_task_status", "orchestrator_help",
		"orchestrator_system_status", "say",
	}
	for _, name := range safe {
		if !IsPublicSafeTool(name) {
			t.Errorf("IsPublicSafeTool(%q) = false, want true", name)
		}
	}
	unsafe := []string{
		"write_file", "execute_code", "batch_replace",
		"delegate_to_orchestrator", "unknown_tool", "",
	}
	for _, name := range unsafe {
		if IsPublicSafeTool(name) {
			t.Errorf("IsPublicSafeTool(%q) = true, want false", name)
		}
	}
}

func TestWrapAudienceMessage(t *testing.T) {
	got := WrapAudienceMessage("hello world", "viewer123")
	want := `[Audience message from viewer123]
"hello world"`
	if got != want {
		t.Errorf("WrapAudienceMessage = %q, want %q", got, want)
	}
}

func TestWrapAudienceMessageEmptySender(t *testing.T) {
	got := WrapAudienceMessage("hi", "")
	if got != `[Audience message from viewer]
"hi"` {
		t.Errorf("WrapAudienceMessage with empty sender = %q", got)
	}
}

func TestPublicRateLimiterAllow(t *testing.T) {
	rl := NewPublicRateLimiter(3, 5*time.Minute)
	sender := "viewer1"
	for i := 0; i < 3; i++ {
		if !rl.Allow(sender) {
			t.Fatalf("Allow #%d returned false, want true", i+1)
		}
	}
	if rl.Allow(sender) {
		t.Error("Allow #4 returned true, want false (rate limited)")
	}
}

func TestPublicRateLimiterDifferentViewers(t *testing.T) {
	rl := NewPublicRateLimiter(2, 5*time.Minute)
	if !rl.Allow("viewerA") {
		t.Error("viewerA #1 should be allowed")
	}
	if !rl.Allow("viewerB") {
		t.Error("viewerB #1 should be allowed")
	}
	if !rl.Allow("viewerA") {
		t.Error("viewerA #2 should be allowed")
	}
	if rl.Allow("viewerA") {
		t.Error("viewerA #3 should be rate limited")
	}
	if !rl.Allow("viewerB") {
		t.Error("viewerB #2 should be allowed")
	}
}

func TestPublicRateLimiterEmptySender(t *testing.T) {
	rl := NewPublicRateLimiter(1, 5*time.Minute)
	if !rl.Allow("") {
		t.Error("empty sender should always be allowed")
	}
	if !rl.Allow("") {
		t.Error("empty sender should always be allowed (second call)")
	}
}

func TestPublicRateLimiterEvictStale(t *testing.T) {
	rl := NewPublicRateLimiter(10, 50*time.Millisecond)
	rl.Allow("viewer1")
	if rl.ViewerCount() != 1 {
		t.Fatalf("ViewerCount = %d, want 1", rl.ViewerCount())
	}
	time.Sleep(60 * time.Millisecond)
	rl.EvictStale()
	if rl.ViewerCount() != 0 {
		t.Errorf("ViewerCount after eviction = %d, want 0", rl.ViewerCount())
	}
}

func TestPublicRateLimiterWindowReset(t *testing.T) {
	rl := NewPublicRateLimiter(1, 5*time.Minute)
	if !rl.Allow("viewer1") {
		t.Fatal("first call should be allowed")
	}
	if rl.Allow("viewer1") {
		t.Error("second call within window should be rate limited")
	}
}

func TestIsPublicSession(t *testing.T) {
	if !IsPublicSession("pub_room123_viewer456") {
		t.Error("IsPublicSession(pub_room123_viewer456) = false, want true")
	}
	if IsPublicSession("regular_session_id") {
		t.Error("IsPublicSession(regular_session_id) = true, want false")
	}
	if IsPublicSession("") {
		t.Error("IsPublicSession('') = true, want false")
	}
}

func TestPublicSessionID(t *testing.T) {
	got := PublicSessionID("room123", "viewer456")
	want := "pub_room123_viewer456"
	if got != want {
		t.Errorf("PublicSessionID = %q, want %q", got, want)
	}
}

func TestPublicSessionIDDefaults(t *testing.T) {
	got := PublicSessionID("", "")
	if got != "pub_default_anon" {
		t.Errorf("PublicSessionID with empty args = %q, want %q", got, "pub_default_anon")
	}
}
