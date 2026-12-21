package core

import (
	"strings"
	"testing"

	"github.com/daybeam/vortex/schemas"
)

func TestDecisionSecretFields(t *testing.T) {
	cases := []struct {
		name string
		in   map[string]any
		want []string
	}{
		{
			name: "nil schema",
			in:   nil,
			want: nil,
		},
		{
			name: "no properties",
			in:   map[string]any{"type": "object"},
			want: nil,
		},
		{
			name: "format password",
			in: map[string]any{"properties": map[string]any{
				"api_key": map[string]any{"type": "string", "format": "password"},
				"region":  map[string]any{"type": "string"},
			}},
			want: []string{"api_key"},
		},
		{
			name: "writeOnly",
			in: map[string]any{"properties": map[string]any{
				"token": map[string]any{"type": "string", "writeOnly": true},
			}},
			want: []string{"token"},
		},
		{
			name: "secret flag",
			in: map[string]any{"properties": map[string]any{
				"password": map[string]any{"type": "string", "secret": true},
			}},
			want: []string{"password"},
		},
		{
			name: "x-secret flag",
			in: map[string]any{"properties": map[string]any{
				"private_key": map[string]any{"type": "string", "x-secret": true},
			}},
			want: []string{"private_key"},
		},
		{
			name: "multiple fields are sorted",
			in: map[string]any{"properties": map[string]any{
				"zeta":  map[string]any{"type": "string", "format": "password"},
				"alpha": map[string]any{"type": "string", "secret": true},
				"plain": map[string]any{"type": "string"},
			}},
			want: []string{"alpha", "zeta"},
		},
		{
			name: "malformed property",
			in: map[string]any{"properties": map[string]any{
				"broken": "not-an-object",
			}},
			want: nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := decisionSecretFields(tc.in)
			if len(got) != len(tc.want) {
				t.Fatalf("decisionSecretFields = %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("decisionSecretFields = %v, want %v", got, tc.want)
				}
			}
		})
	}
}

// TestSubmitDecisionRejectsCredentialFormPayload is the v1.5 red-line
// regression: a form decision whose schema declares a credential field must
// fail before the payload is written to AdditionalPromptContext (the first of
// the four leak hops). The same decision without secret fields must still
// accept its payload through the v1.3 channel.
func TestSubmitDecisionRejectsCredentialFormPayload(t *testing.T) {
	engine, _ := newAnswerTestEngine(t)
	taskID := "p22_secret_form"
	dec := &schemas.Decision{
		ID:      "dec_secret",
		StepID:  "s1",
		Type:    schemas.DecisionCapabilityRequired,
		Kind:    schemas.DecisionKindForm,
		Options: []string{"submit", "cancel"},
		ResponseSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"api_key": map[string]any{"type": "string", "format": "password"},
				"region":  map[string]any{"type": "string"},
			},
			"required": []any{"api_key"},
		},
	}
	graph := &schemas.TaskGraph{
		TaskID: taskID,
		Status: schemas.GraphRunning,
		Steps: map[string]*schemas.Step{
			"s1": {ID: "s1", RoleID: "r", Task: "collect", Status: schemas.StepBlocked},
		},
		PendingDecisions: []*schemas.Decision{dec},
	}
	injectTestGraph(t, engine, graph)
	engine.doneChans[taskID] = make(chan struct{})

	leakyPayload := `{"api_key":"sk-live-123","region":"us"}`
	err := engine.SubmitDecisionWithPayload(taskID, dec.ID, "submit", leakyPayload)
	if err == nil {
		t.Fatal("credential form payload must be rejected")
	}
	if !strings.Contains(err.Error(), "api_key") {
		t.Fatalf("error must name the offending field, got: %v", err)
	}
	if got := graph.Steps["s1"].AdditionalPromptContext; got != "" {
		t.Fatalf("AdditionalPromptContext must stay empty, got %q", got)
	}
	if got := graph.Steps["s1"].AdditionalPromptContext; strings.Contains(got, "sk-live-123") {
		t.Fatal("the credential reached the prompt context (entry-time leak)")
	}
	if len(graph.PendingDecisions) != 1 {
		t.Fatalf("the decision must stay pending after fail-fast, got %d", len(graph.PendingDecisions))
	}

	// The non-secret form still uses the v1.3 channel.
	dec.ResponseSchema = map[string]any{
		"type": "object",
		"properties": map[string]any{
			"region": map[string]any{"type": "string"},
		},
	}
	cleanPayload := `{"region":"us"}`
	if err := engine.SubmitDecisionWithPayload(taskID, dec.ID, "submit", cleanPayload); err != nil {
		t.Fatalf("non-secret form payload must still be accepted: %v", err)
	}
	if got := graph.Steps["s1"].AdditionalPromptContext; got != cleanPayload {
		t.Fatalf("AdditionalPromptContext = %q, want %q", got, cleanPayload)
	}
}
