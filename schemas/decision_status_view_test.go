package schemas

import (
	"testing"
	"time"
)

func TestStatusViewExposesInputDecisionKindAndSchema(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"text": map[string]any{"type": "string"},
		},
	}
	g := &TaskGraph{
		TaskID: "task_input",
		Status: GraphRunning,
		Steps:  map[string]*Step{"s1": {ID: "s1", Status: StepPending}},
		PendingDecisions: []*Decision{{
			ID:             "dec_input",
			StepID:         "s1",
			Type:           DecisionInputRequired,
			Kind:           DecisionKindForm,
			ResponseSchema: schema,
			Options:        []string{"submit", "cancel"},
			Created:        time.Now(),
		}},
	}
	view := g.ToStatusDictView("full")
	decisions, ok := view["pending_decisions"].([]map[string]any)
	if !ok || len(decisions) != 1 {
		t.Fatalf("pending_decisions = %#v", view["pending_decisions"])
	}
	if decisions[0]["kind"] != DecisionKindForm {
		t.Fatalf("kind = %#v, want form", decisions[0]["kind"])
	}
	if decisions[0]["response_schema"] == nil {
		t.Fatal("response_schema was not exposed in status view")
	}
}
