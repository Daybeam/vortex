package core

import (
	"path/filepath"
	"testing"

	"github.com/daybeam/vortex/config"
	"github.com/daybeam/vortex/schemas"
)

// helper: create a GroupDispatcher with a registry that has the given roles registered.
func newTestDispatcher(t *testing.T, roleIDs ...string) *GroupDispatcher {
	t.Helper()
	reg, _ := config.NewRegistry(filepath.Join(t.TempDir(), "config.json"))
	for _, id := range roleIDs {
		reg.Roles[id] = &config.Role{ID: id, Name: id}
	}
	return &GroupDispatcher{registry: reg}
}

// ─── 4.1: optional member gets skip FailurePolicy ──────────────────────────

func TestMemberStepInput_OptionalGetsSkipPolicy(t *testing.T) {
	gd := newTestDispatcher(t, "worker")
	group := &config.RoleGroup{ID: "g", Policy: config.GroupPolicySequential}
	m := config.GroupMember{RoleID: "worker", Optional: true, TaskTemplate: "work"}

	inp := gd.memberStepInput(group, 0, m, "task", nil)
	if inp == nil {
		t.Fatal("expected non-nil step input for valid optional member")
	}
	if inp.FailurePolicy == nil || inp.FailurePolicy.OnFailure != "skip" {
		t.Fatalf("optional member should have FailurePolicy=skip, got %#v", inp.FailurePolicy)
	}
}

func TestMemberStepInput_NonOptionalNoPolicy(t *testing.T) {
	gd := newTestDispatcher(t, "worker")
	group := &config.RoleGroup{ID: "g", Policy: config.GroupPolicySequential}
	m := config.GroupMember{RoleID: "worker", TaskTemplate: "work"}

	inp := gd.memberStepInput(group, 0, m, "task", nil)
	if inp == nil {
		t.Fatal("expected non-nil step input")
	}
	if inp.FailurePolicy != nil {
		t.Fatalf("non-optional member should have nil FailurePolicy, got %#v", inp.FailurePolicy)
	}
}

// ─── 4.2: dangling role_id skipped + dependency re-linking ─────────────────

func TestExpandSequential_DanglingRoleSkipped(t *testing.T) {
	gd := newTestDispatcher(t, "a", "c") // "b" is NOT registered
	group := &config.RoleGroup{
		ID: "seq", Policy: config.GroupPolicySequential,
		Members: []config.GroupMember{
			{RoleID: "a", TaskTemplate: "A {{input}}"},
			{RoleID: "b", TaskTemplate: "B {{input}}"}, // dangling
			{RoleID: "c", TaskTemplate: "C {{input}}"},
		},
	}
	inputs, err := gd.expandSequential(group, "task", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(inputs) != 2 {
		t.Fatalf("expected 2 valid steps (a, c), got %d", len(inputs))
	}
	// "c" (inputs[1]) should depend on "a" (inputs[0]), not the skipped "b"
	if len(inputs[1].DependsOn) != 1 || inputs[1].DependsOn[0] != inputs[0].ID {
		t.Fatalf("step c should depend on step a (re-linked), got DependsOn=%v", inputs[1].DependsOn)
	}
}

func TestExpandParallel_DanglingRoleSkipped(t *testing.T) {
	gd := newTestDispatcher(t, "a", "c") // "b" is NOT registered
	group := &config.RoleGroup{
		ID: "par", Policy: config.GroupPolicyParallel,
		AggregatorRoleID: "agg",
		Members: []config.GroupMember{
			{RoleID: "a", TaskTemplate: "A {{input}}"},
			{RoleID: "b", TaskTemplate: "B {{input}}"}, // dangling
			{RoleID: "c", TaskTemplate: "C {{input}}"},
		},
	}
	inputs, err := gd.expandParallel(group, "task", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// 2 valid members + 1 aggregator = 3
	if len(inputs) != 3 {
		t.Fatalf("expected 3 steps, got %d", len(inputs))
	}
	agg := inputs[2]
	// Aggregator should depend on only the 2 valid members, not "b"
	if len(agg.DependsOn) != 2 {
		t.Fatalf("aggregator should depend on 2 valid members, got %d", len(agg.DependsOn))
	}
	for _, dep := range agg.DependsOn {
		if dep == inputs[0].ID || dep == inputs[1].ID {
			continue
		}
		t.Fatalf("aggregator has unexpected dependency: %s", dep)
	}
}

func TestExpandVoting_DanglingRoleSkipped(t *testing.T) {
	gd := newTestDispatcher(t, "a", "c") // "b" is NOT registered
	group := &config.RoleGroup{
		ID: "vote", Policy: config.GroupPolicyVoting,
		Members: []config.GroupMember{
			{RoleID: "a", TaskTemplate: "A {{input}}", Weight: 1},
			{RoleID: "b", TaskTemplate: "B {{input}}", Weight: 2}, // dangling
			{RoleID: "c", TaskTemplate: "C {{input}}", Weight: 3},
		},
	}
	inputs, err := gd.expandVoting(group, "task", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// 2 valid members + 1 aggregator = 3
	if len(inputs) != 3 {
		t.Fatalf("expected 3 steps, got %d", len(inputs))
	}
	// Aggregator should depend on only 2 valid members
	agg := inputs[2]
	if len(agg.DependsOn) != 2 {
		t.Fatalf("aggregator should depend on 2 valid members, got %d", len(agg.DependsOn))
	}
}

func TestExpandChainOfThought_DanglingRoleSkipped(t *testing.T) {
	gd := newTestDispatcher(t, "a", "c") // "b" is NOT registered
	group := &config.RoleGroup{
		ID: "chain", Policy: config.GroupPolicyChainOfThought,
		Members: []config.GroupMember{
			{RoleID: "a", TaskTemplate: "A {{input}}"},
			{RoleID: "b", TaskTemplate: "B {{input}}"}, // dangling
			{RoleID: "c", TaskTemplate: "C {{input}}"},
		},
	}
	inputs, err := gd.expandChainOfThought(group, "task", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(inputs) != 2 {
		t.Fatalf("expected 2 valid steps, got %d", len(inputs))
	}
	// "c" should depend on "a", not the skipped "b"
	if len(inputs[1].DependsOn) != 1 || inputs[1].DependsOn[0] != inputs[0].ID {
		t.Fatalf("step c should depend on step a, got DependsOn=%v", inputs[1].DependsOn)
	}
}

func TestExpandAllDangling_HardError(t *testing.T) {
	gd := newTestDispatcher(t) // no roles registered
	group := &config.RoleGroup{
		ID: "empty", Policy: config.GroupPolicySequential,
		Members: []config.GroupMember{
			{RoleID: "x", TaskTemplate: "X"},
			{RoleID: "y", TaskTemplate: "Y"},
		},
	}
	_, err := gd.expandSequential(group, "task", nil)
	if err == nil {
		t.Fatal("expected hard error when all members are dangling")
	}
}

// ─── 4.3: SOP fallback to members ──────────────────────────────────────────

func TestExpandSOP_MissingSOPFallbackToMembers(t *testing.T) {
	gd := newTestDispatcher(t, "a", "b")
	group := &config.RoleGroup{
		ID: "sopgrp", Policy: config.GroupPolicySOP,
		SOPRef: "nonexistent_sop",
		Members: []config.GroupMember{
			{RoleID: "a", TaskTemplate: "A {{input}}"},
			{RoleID: "b", TaskTemplate: "B {{input}}"},
		},
	}
	inputs, err := gd.expandSOP(group, "task", nil)
	if err != nil {
		t.Fatalf("expected fallback to sequential, got error: %v", err)
	}
	// Should produce 2 sequential steps (a then b)
	if len(inputs) != 2 {
		t.Fatalf("expected 2 steps from member fallback, got %d", len(inputs))
	}
	// Step b should depend on step a (sequential wiring)
	if len(inputs[1].DependsOn) != 1 || inputs[1].DependsOn[0] != inputs[0].ID {
		t.Fatalf("fallback should be sequential: step b should depend on a, got %v", inputs[1].DependsOn)
	}
}

func TestExpandSOP_MissingSOPNoMembers(t *testing.T) {
	gd := newTestDispatcher(t)
	group := &config.RoleGroup{
		ID: "sopgrp", Policy: config.GroupPolicySOP,
		SOPRef: "nonexistent_sop",
	}
	_, err := gd.expandSOP(group, "task", nil)
	if err == nil {
		t.Fatal("expected hard error when SOP missing and no members")
	}
}

// ─── 4.5: SOP ref stamped on expanded steps ────────────────────────────────

func TestExpandSOP_SOPRefStamped(t *testing.T) {
	gd := newTestDispatcher(t, "analyst")
	reg := gd.registry
	reg.Mu.Lock()
	reg.SOPs["review_sop"] = &schemas.SOP{
		ID: "review_sop", Version: "1.2",
		Steps: map[string]schemas.SOPStep{
			"s1": {ID: "s1", Role: "analyst", Task: "review"},
		},
	}
	reg.Mu.Unlock()

	group := &config.RoleGroup{
		ID: "sopgrp", Policy: config.GroupPolicySOP,
		SOPRef: "review_sop",
	}
	inputs, err := gd.expandSOP(group, "task", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(inputs) != 1 {
		t.Fatalf("expected 1 step, got %d", len(inputs))
	}
	if inputs[0].SOPRef != "review_sop" {
		t.Fatalf("expected SOPRef=review_sop, got %q", inputs[0].SOPRef)
	}
}
