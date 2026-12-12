package tools

import (
	"reflect"
	"testing"

	"github.com/daybeam/vortex/schemas"
)

// Tests for buildElicitationParams — verifies that the MCP elicitation
// schema is built correctly for each DecisionKind.
// See docs/plan/mcp-interaction-boundary-revision.md §6 v1.3.

func TestBuildElicitationParams_ChoiceKind(t *testing.T) {
	d := &schemas.Decision{
		ID:      "d1",
		StepID:  "s1",
		Type:    schemas.DecisionStepFailed,
		Kind:    schemas.DecisionKindChoice,
		Options: []string{"retry", "skip", "abort"},
	}

	params := buildElicitationParams(d)

	schema := params.RequestedSchema.(map[string]any)
	props := schema["properties"].(map[string]any)
	choiceSchema := props["choice"].(map[string]any)
	if choiceSchema["type"] != "string" {
		t.Errorf("choice type = %v, want string", choiceSchema["type"])
	}
	enum, ok := choiceSchema["enum"].([]string)
	if !ok || len(enum) != 3 {
		t.Errorf("choice enum = %v, want [retry skip abort]", choiceSchema["enum"])
	}

	// Step_failed with choice kind should have an "output" field.
	if _, ok := props["output"]; !ok {
		t.Error("expected output field for step_failed choice kind")
	}

	// No "response" field for choice kind.
	if _, ok := props["response"]; ok {
		t.Error("expected no response field for choice kind")
	}
}

func TestBuildElicitationParams_ChoiceKind_NoOutputForNonDelegation(t *testing.T) {
	d := &schemas.Decision{
		ID:      "d1",
		StepID:  "s1",
		Type:    schemas.DecisionHumanApprovalRequired,
		Kind:    schemas.DecisionKindChoice,
		Options: []string{"approve", "reject"},
	}

	params := buildElicitationParams(d)

	schema := params.RequestedSchema.(map[string]any)
	props := schema["properties"].(map[string]any)
	// human_approval_required with choice kind should NOT have "output" field.
	if _, ok := props["output"]; ok {
		t.Error("expected no output field for human_approval_required choice kind")
	}
}

func TestBuildElicitationParams_FormKind_WithSchema(t *testing.T) {
	responseSchema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"reason": map[string]any{"type": "string"},
		},
	}
	d := &schemas.Decision{
		ID:              "d1",
		StepID:          "s1",
		Type:            schemas.DecisionStepFailed,
		Kind:            schemas.DecisionKindForm,
		Options:         []string{"submit", "skip"},
		ResponseSchema:  responseSchema,
	}

	params := buildElicitationParams(d)

	schema := params.RequestedSchema.(map[string]any)
	props := schema["properties"].(map[string]any)

	// choice enum should still be present.
	choiceSchema := props["choice"].(map[string]any)
	if choiceSchema["type"] != "string" {
		t.Errorf("choice type = %v, want string", choiceSchema["type"])
	}

	// response field should carry the ResponseSchema.
	responseField, ok := props["response"]
	if !ok {
		t.Fatal("expected response field for form kind")
	}
	// The response field IS the ResponseSchema itself.
	if !reflect.DeepEqual(responseField, responseSchema) {
		t.Errorf("response field = %v, want %v", responseField, responseSchema)
	}

	// No "output" field for form kind.
	if _, ok := props["output"]; ok {
		t.Error("expected no output field for form kind")
	}
}

func TestBuildElicitationParams_FormKind_WithoutSchema(t *testing.T) {
	d := &schemas.Decision{
		ID:      "d1",
		StepID:  "s1",
		Type:    schemas.DecisionStepFailed,
		Kind:    schemas.DecisionKindForm,
		Options: []string{"submit", "skip"},
	}

	params := buildElicitationParams(d)

	schema := params.RequestedSchema.(map[string]any)
	props := schema["properties"].(map[string]any)
	responseField, ok := props["response"].(map[string]any)
	if !ok {
		t.Fatal("expected response field for form kind without schema")
	}
	if responseField["type"] != "object" {
		t.Errorf("response type = %v, want object (fallback)", responseField["type"])
	}
}

func TestBuildElicitationParams_FreeTextKind(t *testing.T) {
	d := &schemas.Decision{
		ID:      "d1",
		StepID:  "s1",
		Type:    schemas.DecisionStepFailed,
		Kind:    schemas.DecisionKindFreeText,
		Options: []string{"submit", "skip"},
	}

	params := buildElicitationParams(d)

	schema := params.RequestedSchema.(map[string]any)
	props := schema["properties"].(map[string]any)
	responseField, ok := props["response"].(map[string]any)
	if !ok {
		t.Fatal("expected response field for free_text kind")
	}
	if responseField["type"] != "string" {
		t.Errorf("response type = %v, want string", responseField["type"])
	}
}

func TestBuildElicitationParams_EditKind_WithSchema(t *testing.T) {
	responseSchema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"task": map[string]any{"type": "string"},
		},
	}
	d := &schemas.Decision{
		ID:              "d1",
		StepID:          "s1",
		Type:            schemas.DecisionStepFailed,
		Kind:            schemas.DecisionKindEdit,
		Options:         []string{"modify_and_resume", "skip"},
		ResponseSchema:  responseSchema,
	}

	params := buildElicitationParams(d)

	schema := params.RequestedSchema.(map[string]any)
	props := schema["properties"].(map[string]any)
	responseField, ok := props["response"]
	if !ok {
		t.Fatal("expected response field for edit kind")
	}
	if !reflect.DeepEqual(responseField, responseSchema) {
		t.Errorf("response field = %v, want %v", responseField, responseSchema)
	}
}

func TestBuildElicitationParams_DefaultKind_IsChoice(t *testing.T) {
	// Empty Kind should be treated as choice (backward-compatible).
	d := &schemas.Decision{
		ID:      "d1",
		StepID:  "s1",
		Type:    schemas.DecisionStepFailed,
		Kind:    "",
		Options: []string{"retry", "skip"},
	}

	params := buildElicitationParams(d)

	schema := params.RequestedSchema.(map[string]any)
	props := schema["properties"].(map[string]any)
	if _, ok := props["response"]; ok {
		t.Error("expected no response field for default (empty) kind")
	}
	// step_failed with choice kind should have output field.
	if _, ok := props["output"]; !ok {
		t.Error("expected output field for step_failed with default kind")
	}
}
