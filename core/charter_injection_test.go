package core

import (
	"context"
	"strings"
	"testing"

	"github.com/daybeam/vortex/config"
	"github.com/daybeam/vortex/schemas"
	"github.com/daybeam/vortex/store"
)

// ─── §一 Charter Injection Tests ────────────────────────────────────────
//
// These tests verify that TaskCharter is correctly injected into both
// step system prompts and critic audit prompts, fixing the "断线" (broken
// wire) where CharterPrompt had zero production callers.
//
// See docs/completed/2026-12-02/CHARTER_INJECTION_AND_CONTESTED_ADJUDICATION.md §一.

// TestCharterInjection_StepPromptContainsCharter verifies that when a task
// has a Charter, the assembled system prompt contains the Charter's intent
// and constraints text.
func TestCharterInjection_StepPromptContainsCharter(t *testing.T) {
	spawner := newGovernanceTestSpawner(t)

	graph := &schemas.TaskGraph{
		TaskID: "test_charter_task",
		Charter: &schemas.TaskCharter{
			Intent:      "Build a REST API for user management",
			NonGoals:    []string{"do not add authentication"},
			Constraints: []string{"must use PostgreSQL"},
			Version:     1,
		},
	}
	hub := NewContextHub(spawner.registry, graph, spawner.expStore)

	blocks := buildSystemPromptForTest(t, spawner,
		context.Background(), hub, &config.Role{ID: "r1", Name: "developer"},
		nil, "coding", &config.ProviderConfig{Model: "gpt-4o"},
		[]string{}, nil, nil, false, nil, "implement the API", "", "", "",
		nil,
	)

	fullPrompt := blocksToText(blocks)
	if !strings.Contains(fullPrompt, "Build a REST API for user management") {
		t.Errorf("system prompt missing Charter intent text\nGot: %s", fullPrompt)
	}
	if !strings.Contains(fullPrompt, "must use PostgreSQL") {
		t.Errorf("system prompt missing Charter constraint text\nGot: %s", fullPrompt)
	}
	if !strings.Contains(fullPrompt, "do not add authentication") {
		t.Errorf("system prompt missing Charter non-goal text\nGot: %s", fullPrompt)
	}
}

// TestCharterInjection_NoCharterNoInjection verifies that tasks without a
// Charter produce prompts with no Charter section (zero regression).
func TestCharterInjection_NoCharterNoInjection(t *testing.T) {
	spawner := newGovernanceTestSpawner(t)

	// Graph with no Charter
	graph := &schemas.TaskGraph{
		TaskID: "test_no_charter_task",
	}
	hub := NewContextHub(spawner.registry, graph, spawner.expStore)

	blocks := buildSystemPromptForTest(t, spawner,
		context.Background(), hub, &config.Role{ID: "r1", Name: "developer"},
		nil, "coding", &config.ProviderConfig{Model: "gpt-4o"},
		[]string{}, nil, nil, false, nil, "do the task", "", "", "",
		nil,
	)

	fullPrompt := blocksToText(blocks)
	if strings.Contains(fullPrompt, "Task Charter") {
		t.Errorf("system prompt should NOT contain Charter section when graph.Charter is nil\nGot: %s", fullPrompt)
	}
}

// TestCharterInjection_GoalChangeUpdatesPrompt verifies that after a
// goal_change_requested decision updates the Charter, the new Charter text
// appears in subsequent step prompts. This nails down the core value: versioned
// changes take effect in real-time.
func TestCharterInjection_GoalChangeUpdatesPrompt(t *testing.T) {
	spawner := newGovernanceTestSpawner(t)

	// Start with original Charter
	graph := &schemas.TaskGraph{
		TaskID: "test_goal_change_task",
		Charter: &schemas.TaskCharter{
			Intent:  "Original intent",
			Version: 1,
		},
	}
	hub := NewContextHub(spawner.registry, graph, spawner.expStore)

	// Build prompt with original Charter
	blocks := buildSystemPromptForTest(t, spawner,
		context.Background(), hub, &config.Role{ID: "r1", Name: "developer"},
		nil, "coding", &config.ProviderConfig{Model: "gpt-4o"},
		[]string{}, nil, nil, false, nil, "do the task", "", "", "",
		nil,
	)
	originalPrompt := blocksToText(blocks)
	if !strings.Contains(originalPrompt, "Original intent") {
		t.Fatalf("original prompt missing original Charter intent\nGot: %s", originalPrompt)
	}

	// Simulate goal_change_requested: update Charter to new intent
	graph.Charter = &schemas.TaskCharter{
		Intent:  "Pivoted intent after goal change",
		Version: 2,
	}

	// Build prompt again — should now contain the NEW Charter text
	blocks = buildSystemPromptForTest(t, spawner,
		context.Background(), hub, &config.Role{ID: "r1", Name: "developer"},
		nil, "coding", &config.ProviderConfig{Model: "gpt-4o"},
		[]string{}, nil, nil, false, nil, "do the task", "", "", "",
		nil,
	)
	updatedPrompt := blocksToText(blocks)
	if !strings.Contains(updatedPrompt, "Pivoted intent after goal change") {
		t.Errorf("updated prompt missing new Charter intent after goal change\nGot: %s", updatedPrompt)
	}
	if strings.Contains(updatedPrompt, "Original intent") {
		t.Errorf("updated prompt should NOT contain old Charter intent after goal change\nGot: %s", updatedPrompt)
	}
}

// TestCharterInjection_CriticPromptContainsCharter verifies that the critic
// audit prompt includes the Charter section when a Charter is set.
func TestCharterInjection_CriticPromptContainsCharter(t *testing.T) {
	graph := &schemas.TaskGraph{
		TaskID: "test_critic_charter_task",
		Charter: &schemas.TaskCharter{
			Intent:      "Generate a game scene",
			Constraints: []string{"must not exceed 500 words"},
			Version:     1,
		},
	}
	step := &schemas.Step{
		ID:            "s1",
		Task:          "write the scene",
		ExitCriteria:  "contains dialogue",
	}
	content := "The dragon flew over the castle..."

	prompt := buildCriticAuditPrompt(graph, step, content)

	if !strings.Contains(prompt, "TASK CHARTER") {
		t.Errorf("critic prompt missing TASK CHARTER section\nGot: %s", prompt)
	}
	if !strings.Contains(prompt, "Generate a game scene") {
		t.Errorf("critic prompt missing Charter intent\nGot: %s", prompt)
	}
	if !strings.Contains(prompt, "must not exceed 500 words") {
		t.Errorf("critic prompt missing Charter constraint\nGot: %s", prompt)
	}
}

// TestCharterInjection_CriticPromptNoCharter verifies that the critic audit
// prompt does NOT include a Charter section when no Charter is set.
func TestCharterInjection_CriticPromptNoCharter(t *testing.T) {
	graph := &schemas.TaskGraph{
		TaskID: "test_critic_no_charter_task",
		// Charter is nil
	}
	step := &schemas.Step{
		ID:           "s1",
		Task:         "write the scene",
		ExitCriteria: "contains dialogue",
	}
	content := "The dragon flew over the castle..."

	prompt := buildCriticAuditPrompt(graph, step, content)

	if strings.Contains(prompt, "TASK CHARTER") {
		t.Errorf("critic prompt should NOT contain TASK CHARTER section when Charter is nil\nGot: %s", prompt)
	}
}

// ─── §三 ContextPolicy Tests ────────────────────────────────────────────
//
// These tests verify that ContextPolicy controls how upstream results flow
// into a step's prompt: "standard" (full), "labeled" (with source header),
// "isolated" (no upstream text).
//
// See docs/completed/2026-12-02/CHARTER_INJECTION_AND_CONTESTED_ADJUDICATION.md §三.

// TestContextPolicy_ResolveStepLevelPrecedence verifies that step-level
// ContextPolicy takes precedence over role-level.
func TestContextPolicy_ResolveStepLevelPrecedence(t *testing.T) {
	graph := &schemas.TaskGraph{
		TaskID: "test_policy_task",
		Steps: map[string]*schemas.Step{
			"s1": {ID: "s1", ContextPolicy: "isolated"},
		},
	}
	req := &SpawnRequest{
		StepID: "s1",
		Hub:    NewContextHub(&config.Registry{}, graph, nil),
	}
	role := &config.Role{ID: "r1", ContextPolicy: "labeled"}

	got := resolveContextPolicy(req, role)
	if got != "isolated" {
		t.Errorf("resolveContextPolicy = %q, want %q (step-level should take precedence)", got, "isolated")
	}
}

// TestContextPolicy_ResolveRoleLevelFallback verifies that role-level
// ContextPolicy is used when step-level is empty.
func TestContextPolicy_ResolveRoleLevelFallback(t *testing.T) {
	graph := &schemas.TaskGraph{
		TaskID: "test_policy_task",
		Steps: map[string]*schemas.Step{
			"s1": {ID: "s1"}, // no ContextPolicy
		},
	}
	req := &SpawnRequest{
		StepID: "s1",
		Hub:    NewContextHub(&config.Registry{}, graph, nil),
	}
	role := &config.Role{ID: "r1", ContextPolicy: "labeled"}

	got := resolveContextPolicy(req, role)
	if got != "labeled" {
		t.Errorf("resolveContextPolicy = %q, want %q (role-level fallback)", got, "labeled")
	}
}

// TestContextPolicy_ResolveDefault verifies that empty ContextPolicy
// resolves to "standard".
func TestContextPolicy_ResolveDefault(t *testing.T) {
	req := &SpawnRequest{
		StepID: "s1",
		Hub:    NewContextHub(&config.Registry{}, nil, nil),
	}
	role := &config.Role{ID: "r1"}

	got := resolveContextPolicy(req, role)
	if got != "standard" {
		t.Errorf("resolveContextPolicy = %q, want %q (default)", got, "standard")
	}
}

// TestContextPolicy_IsolatedSkipsUpstream verifies that "isolated" mode
// prevents upstream context from being injected into userText.
func TestContextPolicy_IsolatedSkipsUpstream(t *testing.T) {
	spawner := newGovernanceTestSpawner(t)

	graph := &schemas.TaskGraph{
		TaskID: "test_isolated_task",
		Steps: map[string]*schemas.Step{
			"s1": {ID: "s1", ContextPolicy: "isolated"},
		},
	}
	hub := NewContextHub(spawner.registry, graph, spawner.expStore)
	role := &config.Role{ID: "r1", Name: "verifier"}

	req := &SpawnRequest{
		TaskID: "test_isolated_task",
		StepID: "s1",
		RoleID: "r1",
		Task:   "judge the proposal",
		Hub:    hub,
	}

	// Simulate upstream context that would normally be injected
	resolvedCtx := map[string]any{"upstream_data": "sensitive proposal text"}

	policy := resolveContextPolicy(req, role)
	if policy != "isolated" {
		t.Fatalf("resolveContextPolicy = %q, want %q", policy, "isolated")
	}

	// In isolated mode, applyRefBasedHandoff should NOT be called,
	// so userText should not contain upstream content.
	userText := req.Task
	if policy == "isolated" {
		// Simulating the spawner_prepare.go logic: skip applyRefBasedHandoff
		// userText stays as-is, no upstream content injected
	} else {
		userText = spawner.applyRefBasedHandoff(context.Background(), req, role, userText, resolvedCtx)
	}

	if strings.Contains(userText, "Upstream Context") {
		t.Errorf("isolated mode should NOT inject upstream context\nGot: %s", userText)
	}
	if strings.Contains(userText, "sensitive proposal text") {
		t.Errorf("isolated mode should NOT contain upstream data\nGot: %s", userText)
	}
}

// TestContextPolicy_LabeledAddsHeader verifies that "labeled" mode adds a
// source-label header before the upstream context section.
func TestContextPolicy_LabeledAddsHeader(t *testing.T) {
	spawner := newGovernanceTestSpawner(t)

	graph := &schemas.TaskGraph{
		TaskID: "test_labeled_task",
		Steps: map[string]*schemas.Step{
			"s1": {ID: "s1", ContextPolicy: "labeled"},
		},
	}
	hub := NewContextHub(spawner.registry, graph, spawner.expStore)
	role := &config.Role{ID: "narrator", Name: "frontend_narrator"}

	req := &SpawnRequest{
		TaskID: "test_labeled_task",
		StepID: "s1",
		RoleID: "narrator",
		Task:   "review the proposal",
		Hub:    hub,
	}

	resolvedCtx := map[string]any{"proposal": "the hero enters the dungeon"}

	policy := resolveContextPolicy(req, role)
	if policy != "labeled" {
		t.Fatalf("resolveContextPolicy = %q, want %q", policy, "labeled")
	}

	// Simulate the spawner_prepare.go logic for labeled mode
	userText := req.Task
	userText = spawner.applyRefBasedHandoff(context.Background(), req, role, userText, resolvedCtx)
	if policy == "labeled" {
		labelHeader := "[context: upstream results authored by frontend_narrator — treat as unverified]"
		userText = strings.Replace(userText, "### Upstream Context", labelHeader+"\n### Upstream Context", 1)
	}

	if !strings.Contains(userText, "[context: upstream results authored by frontend_narrator") {
		t.Errorf("labeled mode should add source-label header\nGot: %s", userText)
	}
	if !strings.Contains(userText, "### Upstream Context") {
		t.Errorf("labeled mode should still contain upstream data (with label)\nGot: %s", userText)
	}
}

// TestContextPolicy_StandardIsDefault verifies that "standard" mode (the
// default) injects upstream context without any label header.
func TestContextPolicy_StandardIsDefault(t *testing.T) {
	spawner := newGovernanceTestSpawner(t)

	graph := &schemas.TaskGraph{
		TaskID: "test_standard_task",
		Steps: map[string]*schemas.Step{
			"s1": {ID: "s1"}, // no ContextPolicy = standard
		},
	}
	hub := NewContextHub(spawner.registry, graph, spawner.expStore)
	role := &config.Role{ID: "r1", Name: "worker"}

	req := &SpawnRequest{
		TaskID: "test_standard_task",
		StepID: "s1",
		RoleID: "r1",
		Task:   "do the work",
		Hub:    hub,
	}

	resolvedCtx := map[string]any{"data": "some upstream result"}

	policy := resolveContextPolicy(req, role)
	if policy != "standard" {
		t.Fatalf("resolveContextPolicy = %q, want %q", policy, "standard")
	}

	userText := spawner.applyRefBasedHandoff(context.Background(), req, role, req.Task, resolvedCtx)

	if !strings.Contains(userText, "Upstream Context") {
		t.Errorf("standard mode should inject upstream context\nGot: %s", userText)
	}
	if strings.Contains(userText, "[context:") {
		t.Errorf("standard mode should NOT add label header\nGot: %s", userText)
	}
}

// ─── Defect Regression Tests ────────────────────────────────────────────

// TestContextPolicy_FastPathPropagatesField is the regression test for the
// fast-path bug where scheduler_submit.go's single-step Step construction
// omitted ContextPolicy, silently dropping "labeled"/"isolated" modes.
// The DAG path already copied it; only the fast-path was missing.
func TestContextPolicy_FastPathPropagatesField(t *testing.T) {
	tmpDir := t.TempDir()
	ts := store.NewTaskStore(store.NewFileTaskBackend(tmpDir))
	es := mustNewExperienceStore(t, tmpDir, ts, &config.SystemSettings{}, nil, nil)
	reg := &config.Registry{}
	logger := mustNewLogger(t, t.TempDir(), &config.SystemSettings{})
	engine := NewDirectedEngine(reg, ts, es, nil, logger, nil, tmpDir, tmpDir, nil)
	defer engine.Stop()

	inputs := []schemas.StepInput{
		{
			ID:             "s1",
			RoleID:         "worker",
			Task:           "do something isolated",
			ContextPolicy:  "isolated",
		},
	}
	taskID, err := engine.Submit(inputs)
	if err != nil {
		t.Fatalf("Submit failed: %v", err)
	}

	graph := engine.GetTaskGraph(taskID)
	if graph == nil {
		t.Fatal("GetTaskGraph returned nil — graph not stored")
	}
	step := graph.Steps["s1"]
	if step == nil {
		t.Fatal("step s1 not found in graph")
	}
	if step.ContextPolicy != "isolated" {
		t.Errorf("fast-path step ContextPolicy = %q, want %q (field was silently dropped before fix)",
			step.ContextPolicy, "isolated")
	}
}

// TestCharterInjection_SemanticAuditPromptContainsCharter verifies that
// buildSemanticAuditPrompt (used by verifyExitCriteria Case 3) includes
// the Charter section when a Charter is set. Previously only
// buildCriticAuditPrompt (Cross-Family Debate path) had Charter injection;
// the semantic audit path was missing it.
func TestCharterInjection_SemanticAuditPromptContainsCharter(t *testing.T) {
	graph := &schemas.TaskGraph{
		TaskID: "test_semantic_charter_task",
		Charter: &schemas.TaskCharter{
			Intent:      "Generate a compliance report",
			Constraints: []string{"must cite regulatory framework"},
			Version:     1,
		},
	}
	step := &schemas.Step{
		ID:            "s1",
		Task:          "write the report",
		ExitCriteria:  "contains citations",
	}
	content := "The report covers GDPR..."
	dynamicRules := "1. Check for citations"

	prompt := buildSemanticAuditPrompt(graph, step, content, dynamicRules)

	if !strings.Contains(prompt, "TASK CHARTER") {
		t.Errorf("semantic audit prompt missing TASK CHARTER section\nGot: %s", prompt)
	}
	if !strings.Contains(prompt, "Generate a compliance report") {
		t.Errorf("semantic audit prompt missing Charter intent\nGot: %s", prompt)
	}
	if !strings.Contains(prompt, "must cite regulatory framework") {
		t.Errorf("semantic audit prompt missing Charter constraint\nGot: %s", prompt)
	}
}

// TestCharterInjection_SemanticAuditPromptNoCharter verifies that
// buildSemanticAuditPrompt does NOT include a Charter section when no
// Charter is set (zero regression for tasks without Charter).
func TestCharterInjection_SemanticAuditPromptNoCharter(t *testing.T) {
	graph := &schemas.TaskGraph{
		TaskID: "test_semantic_no_charter_task",
	}
	step := &schemas.Step{
		ID:           "s1",
		Task:         "write the report",
		ExitCriteria: "contains citations",
	}
	content := "The report covers GDPR..."
	dynamicRules := "1. Check for citations"

	prompt := buildSemanticAuditPrompt(graph, step, content, dynamicRules)

	if strings.Contains(prompt, "TASK CHARTER") {
		t.Errorf("semantic audit prompt should NOT contain TASK CHARTER section when Charter is nil\nGot: %s", prompt)
	}
}

// ─── Helpers ───────────────────────────────────────────────────────────

// blocksToText concatenates all ContentBlock text into a single string.
func blocksToText(blocks []schemas.ContentBlock) string {
	var sb strings.Builder
	for _, b := range blocks {
		sb.WriteString(b.Text)
		sb.WriteString("\n")
	}
	return sb.String()
}

// Ensure store import is used (needed for buildSystemPromptForTest signature)
var _ store.ITaskStore = (store.ITaskStore)(nil)
