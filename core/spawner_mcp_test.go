package core

import (
	"strings"
	"testing"

	"github.com/daybeam/vortex/config"
	"github.com/daybeam/vortex/pkg/filters"
)

// ── splitToolName ─────────────────────────────────────────────────────────

func TestSplitToolName_NamespacedTool(t *testing.T) {
	ns, verb := splitToolName("venmo__remind_payment_request")
	if ns != "venmo" || verb != "remind_payment_request" {
		t.Errorf("splitToolName(venmo__remind_payment_request) = (%q, %q), want (venmo, remind_payment_request)", ns, verb)
	}
}

func TestSplitToolName_DoubleUnderscoreInVerb(t *testing.T) {
	// Only the last "__" splits: namespace is everything before it.
	ns, verb := splitToolName("app__sub__do_thing")
	if ns != "app__sub" || verb != "do_thing" {
		t.Errorf("splitToolName(app__sub__do_thing) = (%q, %q), want (app__sub, do_thing)", ns, verb)
	}
}

func TestSplitToolName_NoNamespace(t *testing.T) {
	ns, verb := splitToolName("remind")
	if ns != "" || verb != "remind" {
		t.Errorf("splitToolName(remind) = (%q, %q), want (, remind)", ns, verb)
	}
}

// ── containsStr ───────────────────────────────────────────────────────────

func TestContainsStr_Found(t *testing.T) {
	if !containsStr([]string{"a", "b", "c"}, "b") {
		t.Error("containsStr should find b in [a b c]")
	}
}

func TestContainsStr_NotFound(t *testing.T) {
	if containsStr([]string{"a", "b"}, "c") {
		t.Error("containsStr should not find c in [a b]")
	}
}

func TestContainsStr_EmptyList(t *testing.T) {
	if containsStr([]string{}, "a") {
		t.Error("containsStr on empty list should return false")
	}
}

// ── nearMissTools ─────────────────────────────────────────────────────────

func TestNearMissTools_SameNamespace(t *testing.T) {
	catalog := []string{
		"venmo__show_transactions",
		"venmo__show_profile",
		"spotify__play_track",
	}
	got := nearMissTools("venmo__remind_payment_request", catalog, 3)
	if len(got) == 0 {
		t.Fatal("expected near-miss suggestions for same namespace")
	}
	for _, name := range got {
		if !strings.HasPrefix(name, "venmo__") {
			t.Errorf("near-miss %q should share the venmo__ namespace", name)
		}
	}
}

func TestNearMissTools_VerbTokenMatch(t *testing.T) {
	catalog := []string{
		"venmo__show_transactions",
		"venmo__remind_payment_request",
		"todoist__create_reminder",
	}
	got := nearMissTools("venmo__remind_request", catalog, 3)
	// "venmo__remind_payment_request" shares namespace + verb token "remind".
	found := false
	for _, name := range got {
		if name == "venmo__remind_payment_request" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected venmo__remind_payment_request in near-miss results, got %v", got)
	}
}

func TestNearMissTools_LimitZero(t *testing.T) {
	catalog := []string{"venmo__show_transactions"}
	if got := nearMissTools("venmo__remind", catalog, 0); got != nil {
		t.Errorf("limit=0 should return nil, got %v", got)
	}
}

func TestNearMissTools_NoMatches(t *testing.T) {
	catalog := []string{"spotify__play_track", "amazon__cancel_order"}
	got := nearMissTools("venmo__remind", catalog, 3)
	if len(got) != 0 {
		t.Errorf("no near-miss expected for unrelated namespaces, got %v", got)
	}
}

func TestNearMissTools_SkipExactMatch(t *testing.T) {
	catalog := []string{"venmo__remind", "venmo__show_transactions"}
	got := nearMissTools("venmo__remind", catalog, 3)
	for _, name := range got {
		if name == "venmo__remind" {
			t.Error("exact match should be excluded from near-miss results")
		}
	}
}

func TestNearMissTools_RespectsLimit(t *testing.T) {
	catalog := []string{
		"venmo__show_a",
		"venmo__show_b",
		"venmo__show_c",
		"venmo__show_d",
	}
	got := nearMissTools("venmo__remind", catalog, 2)
	if len(got) > 2 {
		t.Errorf("should respect limit=2, got %d results", len(got))
	}
}

// ── unknownToolFeedback ───────────────────────────────────────────────────
//
// unknownToolFeedback is a method on *Spawner, but it does not read any
// Spawner fields — it only uses its arguments. A zero-value Spawner is
// sufficient to exercise every branch.

func TestUnknownToolFeedback_PhantomTool(t *testing.T) {
	s := &Spawner{}
	mcp := &config.MCPDef{
		ID:             "venmo-server",
		AvailableTools: []string{"venmo__show_transactions", "venmo__show_profile"},
	}
	got := s.unknownToolFeedback("venmo__remind_payment_request", "venmo-server", mcp)
	if got == "" {
		t.Fatal("phantom tool should produce feedback, not empty string")
	}
	if !strings.Contains(got, "venmo__remind_payment_request") {
		t.Errorf("feedback should name the phantom tool, got: %s", got)
	}
	if !strings.Contains(got, "No such tool") {
		t.Errorf("feedback should say 'No such tool', got: %s", got)
	}
}

func TestUnknownToolFeedback_KnownToolReturnsEmpty(t *testing.T) {
	s := &Spawner{}
	mcp := &config.MCPDef{
		ID:             "venmo-server",
		AvailableTools: []string{"venmo__show_transactions"},
	}
	got := s.unknownToolFeedback("venmo__show_transactions", "venmo-server", mcp)
	if got != "" {
		t.Errorf("known tool should return empty (forward the call), got: %s", got)
	}
}

func TestUnknownToolFeedback_EmptyCatalogReturnsEmpty(t *testing.T) {
	// Cold start: discovery hasn't run, so every name would look unknown.
	s := &Spawner{}
	mcp := &config.MCPDef{
		ID:             "venmo-server",
		AvailableTools: []string{},
	}
	got := s.unknownToolFeedback("venmo__remind", "venmo-server", mcp)
	if got != "" {
		t.Errorf("empty catalog (cold start) should return empty, got: %s", got)
	}
}

func TestUnknownToolFeedback_NilMCPReturnsEmpty(t *testing.T) {
	s := &Spawner{}
	got := s.unknownToolFeedback("venmo__remind", "venmo-server", nil)
	if got != "" {
		t.Errorf("nil MCP should return empty, got: %s", got)
	}
}

func TestUnknownToolFeedback_EmptyMCPIDReturnsEmpty(t *testing.T) {
	s := &Spawner{}
	mcp := &config.MCPDef{
		ID:             "venmo-server",
		AvailableTools: []string{"venmo__show_transactions"},
	}
	got := s.unknownToolFeedback("venmo__remind", "", mcp)
	if got != "" {
		t.Errorf("empty mcpID should return empty, got: %s", got)
	}
}

func TestUnknownToolFeedback_ToolFilterAcceptsReturnsEmpty(t *testing.T) {
	// A tool accepted by the filter but missing from the cached list is a
	// cache gap, not a phantom — the call should be forwarded.
	s := &Spawner{}
	mcp := &config.MCPDef{
		ID:             "venmo-server",
		AvailableTools: []string{"venmo__show_transactions"},
	}
	mcp.ToolFilter = filters.NewCuckooToolFilter(100)
	mcp.ToolFilter.Add("venmo__remind")
	got := s.unknownToolFeedback("venmo__remind", "venmo-server", mcp)
	if got != "" {
		t.Errorf("tool accepted by filter but missing from cache should return empty (cache gap), got: %s", got)
	}
}

func TestUnknownToolFeedback_NearMissSuggestionsIncluded(t *testing.T) {
	s := &Spawner{}
	mcp := &config.MCPDef{
		ID:             "venmo-server",
		AvailableTools: []string{"venmo__show_transactions", "venmo__show_profile", "venmo__remind_payment_request"},
	}
	got := s.unknownToolFeedback("venmo__remind", "venmo-server", mcp)
	if got == "" {
		t.Fatal("phantom tool should produce feedback")
	}
	// Should include near-miss suggestion(s) from the same namespace.
	if !strings.Contains(got, "venmo__remind_payment_request") {
		t.Errorf("feedback should suggest venmo__remind_payment_request as near-miss, got: %s", got)
	}
}

func TestUnknownToolFeedback_NoNearMissGivesGenericHint(t *testing.T) {
	s := &Spawner{}
	mcp := &config.MCPDef{
		ID:             "spotify-server",
		AvailableTools: []string{"spotify__play_track", "spotify__pause"},
	}
	got := s.unknownToolFeedback("gmail__send", "spotify-server", mcp)
	if got == "" {
		t.Fatal("phantom tool should produce feedback")
	}
	if !strings.Contains(got, "Use only tools from the list") {
		t.Errorf("feedback with no near-miss should give generic hint, got: %s", got)
	}
}
