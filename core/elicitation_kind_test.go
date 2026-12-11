package core

import (
	"testing"

	"github.com/daybeam/vortex/schemas"
)

// Tests for B-Class Elicitation Kind support:
// extractJSON, resolveNonInteractiveDecision non-choice dispatch,
// and applyDecisionChoiceLocked non-choice payload handling.
// See docs/plan/mcp-interaction-boundary-revision.md §6 v1.3.

// --- extractJSON ---

func TestExtractJSON_PlainObject(t *testing.T) {
	input := `{"choice":"skip","response":{"reason":"done"}}`
	got := extractJSON(input)
	if got != input {
		t.Errorf("extractJSON(%q) = %q, want %q", input, got, input)
	}
}

func TestExtractJSON_MarkdownFence(t *testing.T) {
	input := "```json\n{\"choice\":\"skip\"}\n```"
	got := extractJSON(input)
	want := `{"choice":"skip"}`
	if got != want {
		t.Errorf("extractJSON(%q) = %q, want %q", input, got, want)
	}
}

func TestExtractJSON_ProseAroundJSON(t *testing.T) {
	input := `Here is my decision: {"choice":"retry"} that's all.`
	got := extractJSON(input)
	want := `{"choice":"retry"}`
	if got != want {
		t.Errorf("extractJSON(%q) = %q, want %q", input, got, want)
	}
}

func TestExtractJSON_NoBraces(t *testing.T) {
	got := extractJSON("no json here")
	if got != "" {
		t.Errorf("extractJSON(%q) = %q, want empty", "no json here", got)
	}
}

func TestExtractJSON_EmptyInput(t *testing.T) {
	got := extractJSON("")
	if got != "" {
		t.Errorf("extractJSON(\"\") = %q, want empty", got)
	}
}

func TestExtractJSON_ReversedBraces(t *testing.T) {
	// } before { — invalid, should return empty.
	got := extractJSON("} {")
	if got != "" {
		t.Errorf("extractJSON(%q) = %q, want empty", "} {", got)
	}
}

// --- resolveNonInteractiveDecision: non-choice fail-fast ---

func TestResolveNonInteractive_FormKind_NoDecider_FailFast(t *testing.T) {
	s, _ := newAbortTestEngine(t)
	defer s.Stop()

	// spawner is nil in test engine, so non-choice kind must fail-fast
	// to conservative default rather than hanging.
	choice, payload := s.resolveNonInteractiveDecision(
		"", "task-1", "dec-1", "step-1",
		schemas.DecisionStepFailed,
		map[string]any{"prompt": "enter reason"},
		[]string{"skip", "retry", "abort"},
		false, "",
		schemas.DecisionKindForm,
		map[string]any{"type": "object"},
	)

	// Should pick "skip" (conservative default for step_failed).
	if choice != "skip" {
		t.Errorf("choice = %q, want skip (conservative default)", choice)
	}
	if payload != "" {
		t.Errorf("payload = %q, want empty (no decider ran)", payload)
	}
}

func TestResolveNonInteractive_FreeTextKind_NoDecider_FailFast(t *testing.T) {
	s, _ := newAbortTestEngine(t)
	defer s.Stop()

	choice, payload := s.resolveNonInteractiveDecision(
		"", "task-1", "dec-1", "step-1",
		schemas.DecisionStepFailed,
		map[string]any{"prompt": "describe issue"},
		[]string{"skip", "retry", "abort"},
		false, "",
		schemas.DecisionKindFreeText,
		nil,
	)

	if choice != "skip" {
		t.Errorf("choice = %q, want skip", choice)
	}
	if payload != "" {
		t.Errorf("payload = %q, want empty", payload)
	}
}

func TestResolveNonInteractive_EditKind_NoDecider_FailFast(t *testing.T) {
	s, _ := newAbortTestEngine(t)
	defer s.Stop()

	choice, payload := s.resolveNonInteractiveDecision(
		"", "task-1", "dec-1", "step-1",
		schemas.DecisionStepFailed,
		map[string]any{"prompt": "edit task"},
		[]string{"modify_and_resume", "skip", "abort"},
		false, "",
		schemas.DecisionKindEdit,
		map[string]any{"type": "object"},
	)

	// For step_failed, preferences are [skip, retry, refine_and_retry, abort].
	// "modify_and_resume" is not in preferences, so "skip" should be picked.
	if choice != "skip" {
		t.Errorf("choice = %q, want skip", choice)
	}
	if payload != "" {
		t.Errorf("payload = %q, want empty", payload)
	}
}

func TestResolveNonInteractive_ChoiceKind_StillWorks(t *testing.T) {
	s, _ := newAbortTestEngine(t)
	defer s.Stop()

	// Choice kind with no decider and no system one should fall through
	// to conservative default — same as before the Kind feature.
	choice, payload := s.resolveNonInteractiveDecision(
		"", "task-1", "dec-1", "step-1",
		schemas.DecisionStepFailed,
		map[string]any{"prompt": "pick action"},
		[]string{"skip", "retry", "abort"},
		false, "",
		schemas.DecisionKindChoice,
		nil,
	)

	if choice != "skip" {
		t.Errorf("choice = %q, want skip", choice)
	}
	if payload != "" {
		t.Errorf("payload = %q, want empty", payload)
	}
}

func TestResolveNonInteractive_EmptyKind_TreatedAsChoice(t *testing.T) {
	s, _ := newAbortTestEngine(t)
	defer s.Stop()

	choice, _ := s.resolveNonInteractiveDecision(
		"", "task-1", "dec-1", "step-1",
		schemas.DecisionStepFailed,
		nil,
		[]string{"skip", "retry", "abort"},
		false, "",
		"", // empty kind = backward-compatible choice
		nil,
	)

	if choice != "skip" {
		t.Errorf("choice = %q, want skip", choice)
	}
}

// --- applyDecisionChoiceLocked: non-choice payload ---

func TestApplyDecisionChoiceLocked_ModifyAndResume_WithPayload(t *testing.T) {
	s, _ := newAbortTestEngine(t)
	defer s.Stop()

	graph := &schemas.TaskGraph{
		TaskID: "task-modify-1",
		Steps:  make(map[string]*schemas.Step),
		Status: schemas.GraphRunning,
	}
	step := &schemas.Step{
		ID:     "s1",
		Status: schemas.StepBlocked,
		Task:   "original task text",
	}
	graph.Steps["s1"] = step
	injectTestGraph(t, s, graph)

	dec := &schemas.Decision{
		ID:     "dec-1",
		StepID: "s1",
		Type:   schemas.DecisionStepFailed,
		Kind:   schemas.DecisionKindEdit,
	}

	payload := `{"task":"revised task instruction"}`
	err := s.applyDecisionChoiceLocked("task-modify-1", graph, step, dec, "modify_and_resume", payload)
	if err != nil {
		t.Fatalf("applyDecisionChoiceLocked: %v", err)
	}

	if step.Task != "revised task instruction" {
		t.Errorf("step.Task = %q, want %q", step.Task, "revised task instruction")
	}
	if step.Status != schemas.StepPending {
		t.Errorf("step.Status = %v, want StepPending", step.Status)
	}
}

func TestApplyDecisionChoiceLocked_ModifyAndResume_NoPayload(t *testing.T) {
	s, _ := newAbortTestEngine(t)
	defer s.Stop()

	graph := &schemas.TaskGraph{
		TaskID: "task-modify-2",
		Steps:  make(map[string]*schemas.Step),
		Status: schemas.GraphRunning,
	}
	step := &schemas.Step{
		ID:     "s1",
		Status: schemas.StepBlocked,
		Task:   "original task text",
	}
	graph.Steps["s1"] = step
	injectTestGraph(t, s, graph)

	dec := &schemas.Decision{
		ID:     "dec-1",
		StepID: "s1",
		Type:   schemas.DecisionStepFailed,
		Kind:   schemas.DecisionKindEdit,
	}

	err := s.applyDecisionChoiceLocked("task-modify-2", graph, step, dec, "modify_and_resume", "")
	if err != nil {
		t.Fatalf("applyDecisionChoiceLocked: %v", err)
	}

	// Without payload, task text should remain unchanged.
	if step.Task != "original task text" {
		t.Errorf("step.Task = %q, want %q (unchanged)", step.Task, "original task text")
	}
	if step.Status != schemas.StepPending {
		t.Errorf("step.Status = %v, want StepPending", step.Status)
	}
}

func TestApplyDecisionChoiceLocked_ModifyAndResume_InvalidPayloadJSON(t *testing.T) {
	s, _ := newAbortTestEngine(t)
	defer s.Stop()

	graph := &schemas.TaskGraph{
		TaskID: "task-modify-3",
		Steps:  make(map[string]*schemas.Step),
		Status: schemas.GraphRunning,
	}
	step := &schemas.Step{
		ID:     "s1",
		Status: schemas.StepBlocked,
		Task:   "original task text",
	}
	graph.Steps["s1"] = step
	injectTestGraph(t, s, graph)

	dec := &schemas.Decision{
		ID:     "dec-1",
		StepID: "s1",
		Type:   schemas.DecisionStepFailed,
		Kind:   schemas.DecisionKindEdit,
	}

	// Invalid JSON payload should not cause an error — just leave task unchanged.
	err := s.applyDecisionChoiceLocked("task-modify-3", graph, step, dec, "modify_and_resume", "not json")
	if err != nil {
		t.Fatalf("applyDecisionChoiceLocked: %v", err)
	}

	if step.Task != "original task text" {
		t.Errorf("step.Task = %q, want %q (unchanged on invalid JSON)", step.Task, "original task text")
	}
	if step.Status != schemas.StepPending {
		t.Errorf("step.Status = %v, want StepPending", step.Status)
	}
}

func TestApplyDecisionChoiceLocked_ModifyAndResume_PayloadWithoutTaskField(t *testing.T) {
	s, _ := newAbortTestEngine(t)
	defer s.Stop()

	graph := &schemas.TaskGraph{
		TaskID: "task-modify-4",
		Steps:  make(map[string]*schemas.Step),
		Status: schemas.GraphRunning,
	}
	step := &schemas.Step{
		ID:     "s1",
		Status: schemas.StepBlocked,
		Task:   "original task text",
	}
	graph.Steps["s1"] = step
	injectTestGraph(t, s, graph)

	dec := &schemas.Decision{
		ID:     "dec-1",
		StepID: "s1",
		Type:   schemas.DecisionStepFailed,
		Kind:   schemas.DecisionKindEdit,
	}

	// Valid JSON but no "task" field — should not modify step.Task.
	payload := `{"reason":"no task field here"}`
	err := s.applyDecisionChoiceLocked("task-modify-4", graph, step, dec, "modify_and_resume", payload)
	if err != nil {
		t.Fatalf("applyDecisionChoiceLocked: %v", err)
	}

	if step.Task != "original task text" {
		t.Errorf("step.Task = %q, want %q (unchanged when no task field)", step.Task, "original task text")
	}
}
