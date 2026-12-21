package core

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/daybeam/vortex/config"
	"github.com/daybeam/vortex/core/obs"
	"github.com/daybeam/vortex/providers"
)

// ─── Why these tests exist ────────────────────────────────────────────────
//
// The planner is supposed to produce a plan, never to execute it. Until now
// nothing enforced that: buildMCPServers attached the _core server to every
// spawn, and processToolCalls dispatched any CoreToolNames match without
// looking at the role. Role.CoreTools closes both ends, and the two halves are
// separately testable — the schema half here, the dispatch half through
// coreToolPolicy.allows (the exact predicate processToolCalls consults).

func roleWithCoreTools(id string, coreTools []string) *config.Role {
	return &config.Role{ID: id, Name: id, CoreTools: coreTools}
}

// TestCoreToolPolicy_NilMeansUnrestricted pins the RESTORED default (A6,
// eval FINDINGS.md §A6, 2026-10-22): an absent core_tools field means every
// core tool. The same-day flip to "absent = none" was reverted by product
// decision — core tools are part of the engine's operating mechanism (step
// hand-offs via the shared output directory; verification methods name
// read_file), so roles that say nothing keep the default surface. Narrowing
// stays opt-in per role (task_planner declares []); ["*"] is the explicit
// form of the default (see TestCoreToolPolicy_WildcardMeansUnrestricted).
func TestCoreToolPolicy_NilMeansUnrestricted(t *testing.T) {
	reg := newTestRegistry(roleWithCoreTools("executor", nil))
	s := &Spawner{registry: reg}

	p := s.coreToolPolicyFor("executor")
	if p.restricted {
		t.Fatal("nil core_tools must mean unrestricted (A6 revert: default-on)")
	}
	for name := range CoreToolNames {
		if !p.allows(name) {
			t.Fatalf("%s must be allowed for an unrestricted role", name)
		}
	}
	if got := len(p.filter(CoreToolDefinitions())); got != len(CoreToolDefinitions()) {
		t.Fatalf("filter dropped tools for an unrestricted role: %d", got)
	}
}

// TestCoreToolPolicy_WildcardMeansUnrestricted pins the explicit escape
// hatch: ["*"] restores the pre-A6 behavior for legacy configs that relied
// on the unrestricted default.
func TestCoreToolPolicy_WildcardMeansUnrestricted(t *testing.T) {
	reg := newTestRegistry(roleWithCoreTools("executor", []string{"*"}))
	s := &Spawner{registry: reg}

	p := s.coreToolPolicyFor("executor")
	if p.restricted {
		t.Fatal("core_tools [\"*\"] must mean unrestricted")
	}
	for name := range CoreToolNames {
		if !p.allows(name) {
			t.Fatalf("%s must be allowed for a wildcard role", name)
		}
	}
	if got := len(p.filter(CoreToolDefinitions())); got != len(CoreToolDefinitions()) {
		t.Fatalf("filter dropped tools for a wildcard role: %d", got)
	}
}

// TestCoreToolPolicy_EmptySliceDeniesEverything is the planner's case: it must
// not be able to run code, write files, or read arbitrary paths while planning.
func TestCoreToolPolicy_EmptySliceDeniesEverything(t *testing.T) {
	reg := newTestRegistry(roleWithCoreTools("task_planner", []string{}))
	s := &Spawner{registry: reg}

	p := s.coreToolPolicyFor("task_planner")
	if !p.restricted {
		t.Fatal("an empty (non-nil) core_tools must mean restricted")
	}
	if p.allows("execute_code") {
		t.Fatal("task_planner must not be allowed execute_code")
	}
	if got := len(p.filter(CoreToolDefinitions())); got != 0 {
		t.Fatalf("expected no core tool definitions, got %d", got)
	}
}

// TestCoreToolPolicy_SubsetKeepsOnlyNamed guards the middle case and the order
// of the surviving definitions (prompt stability depends on it).
func TestCoreToolPolicy_SubsetKeepsOnlyNamed(t *testing.T) {
	reg := newTestRegistry(roleWithCoreTools("reader", []string{"read_file"}))
	s := &Spawner{registry: reg}

	p := s.coreToolPolicyFor("reader")
	if !p.allows("read_file") {
		t.Fatal("read_file was declared and must be allowed")
	}
	if p.allows("execute_code") {
		t.Fatal("execute_code was not declared and must be denied")
	}

	var order []string
	for _, d := range p.filter(CoreToolDefinitions()) {
		order = append(order, d.Name)
	}
	if len(order) != 1 || order[0] != "read_file" {
		t.Fatalf("expected exactly [read_file], got %v", order)
	}
}

// TestCoreToolPolicy_UnknownNamesCannotWidenSurface: a typo in config must not
// accidentally grant anything, and must not panic.
func TestCoreToolPolicy_UnknownNamesCannotWidenSurface(t *testing.T) {
	reg := newTestRegistry(roleWithCoreTools("typo", []string{"execute_cod", "rm_rf"}))
	s := &Spawner{registry: reg}

	p := s.coreToolPolicyFor("typo")
	if !p.restricted {
		t.Fatal("a non-nil list must restrict even when every entry is bogus")
	}
	for name := range CoreToolNames {
		if p.allows(name) {
			t.Fatalf("%s must not be allowed by a config that never named it", name)
		}
	}
}

// TestCoreToolPolicy_UnknownRoleIsUnrestricted keeps nil-safety honest: a
// missing role must not silently forbid everything (that would break callers
// that pass a generated role id the registry has not seen).
func TestCoreToolPolicy_UnknownRoleIsUnrestricted(t *testing.T) {
	s := &Spawner{registry: newTestRegistry()}
	if p := s.coreToolPolicyFor("nobody"); p.restricted {
		t.Fatal("unknown role must fall back to unrestricted")
	}
	var nilSpawner *Spawner
	if p := nilSpawner.coreToolPolicyFor("x"); p.restricted {
		t.Fatal("nil spawner must fall back to unrestricted")
	}
}

// TestBuildMCPServers_PlannerGetsNoCoreServer is the assembly half of the
// defence: the planner's prompt must not even advertise execute_code, or the
// instruction "do not execute" is competing with a tool that invites it.
func TestBuildMCPServers_PlannerGetsNoCoreServer(t *testing.T) {
	reg := newTestRegistry(
		roleWithCoreTools("task_planner", []string{}),
		roleWithCoreTools("executor", nil), // nil = unrestricted (A6 revert)
	)
	s := &Spawner{registry: reg}

	// nil bindings: no MCPs to walk, which is exactly the planner's shape
	// (task_planner binds nothing).
	planned := s.buildMCPServers(context.Background(), nil, "task_x", nil, "p", "task_planner", "")
	for _, srv := range planned {
		if srv.Name == "_core" {
			t.Fatal("task_planner must not receive the _core server")
		}
	}

	exec := s.buildMCPServers(context.Background(), nil, "task_x", nil, "p", "executor", "")
	found := false
	for _, srv := range exec {
		if srv.Name == "_core" {
			found = true
			if len(srv.Tools) != len(CoreToolDefinitions()) {
				t.Fatalf("executor must keep the full core surface, got %d", len(srv.Tools))
			}
		}
	}
	if !found {
		t.Fatal("an unrestricted role must still receive the _core server")
	}
}

// TestProcessToolCalls_CoreToolRefusalEmitsAuthzEvent pins the audit split
// (skilder, arXiv 2609.28693): when a role-scoped core tool call is refused
// at dispatch, the denial must surface as EventCoreToolRefused in the event
// stream — an authorization outcome countable separately from the model
// naming a nonexistent tool (selection failure). Before 2026-12-13 the
// refusal only incremented the orchestrator.calls.core_tool_refused metric
// and was invisible to audit subscribers.
func TestProcessToolCalls_CoreToolRefusalEmitsAuthzEvent(t *testing.T) {
	reg := newTestRegistry(roleWithCoreTools("planner", []string{})) // task_planner: no core tools
	logger := mustNewLogger(t, mustTempDir(t, "core_refused"), nil)
	defer logger.Close()
	sub := logger.SubscribeEvents()
	defer logger.UnsubscribeEvents(sub)

	s := &Spawner{registry: reg, logger: logger}
	req := &SpawnRequest{TaskID: "t-audit", StepID: "s1", RoleID: "planner"}
	resp := &providers.ProviderResponse{
		ToolCalls: []providers.ToolCall{{Name: "write_file", Arguments: map[string]any{"path": "x.txt"}}},
	}
	state := &toolExecState{
		toolCallCount:  map[string]int{},
		toolFailCount:  map[string]int{},
		resultStreak:   map[string]int{},
		resultLastHash: map[string]uint64{},
	}
	s.processToolCalls(context.Background(), req, resp, nil, "", NewTurnIdempotencyContext(), state)

	// The refusal must reach the model as a tool result (unchanged behavior)…
	if len(state.toolResults) != 1 || !strings.Contains(state.toolResults[0], "Refused") {
		t.Fatalf("expected one Refused tool result, got %v", state.toolResults)
	}
	// …AND the audit stream as an authorization event carrying the specifics.
	select {
	case ev := <-sub:
		if ev.Event != obs.EventCoreToolRefused {
			t.Fatalf("event = %q, want %q", ev.Event, obs.EventCoreToolRefused)
		}
		if ev.TaskID != "t-audit" || ev.StepID != "s1" {
			t.Fatalf("event scope = %q/%q, want t-audit/s1", ev.TaskID, ev.StepID)
		}
		if ev.Detail["tool"] != "write_file" || ev.Detail["role"] != "planner" {
			t.Fatalf("event detail = %v, want tool=write_file role=planner", ev.Detail)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("EventCoreToolRefused was not emitted")
	}
}
