package schemas

import "testing"

func controlMetaFixture() map[string]any {
	return map[string]any{
		"io.orchestrator/control": map[string]any{
			"v":        float64(1),
			"group":    "ghost-driver/recording",
			"template": "toggle_control",
			"actions": []any{
				map[string]any{
					"id":        "start",
					"tool":      "replay_record_start",
					"args_from": "form",
					"schema": map[string]any{
						"type":     "object",
						"required": []any{"goal"},
					},
				},
				map[string]any{"id": "stop", "tool": "replay_record_end"},
			},
			"state_summary_from": "tool_result",
			"state_fields":       []any{"status", "scenario_id", "steps"},
		},
	}
}

func TestParseMCPControlDescriptor(t *testing.T) {
	d, ok := ParseMCPControlDescriptor(controlMetaFixture())
	if !ok {
		t.Fatal("descriptor not parsed")
	}
	if d.Group != "ghost-driver/recording" || d.Template != "toggle_control" {
		t.Fatalf("unexpected descriptor: %+v", d)
	}
	if len(d.Actions) != 2 || d.Actions[0].ArgsFrom != "form" {
		t.Fatalf("unexpected actions: %+v", d.Actions)
	}
	if a := d.Action("stop"); a == nil || a.Tool != "replay_record_end" {
		t.Fatalf("stop action missing: %+v", a)
	}
	if len(d.StateFields) != 3 || d.StateFields[1] != "scenario_id" {
		t.Fatalf("unexpected state fields: %v", d.StateFields)
	}
}

func TestParseMCPControlDescriptorRejectsMalformed(t *testing.T) {
	cases := []map[string]any{
		nil,
		{},
		{"io.orchestrator/control": "x"},
		{"io.orchestrator/control": map[string]any{"group": "g"}},
		{"io.orchestrator/control": map[string]any{"group": "g", "template": "t"}},
		{"io.orchestrator/control": map[string]any{
			"group": "g", "template": "t",
			"actions": []any{map[string]any{"id": "", "tool": ""}},
		}},
	}
	for i, meta := range cases {
		if _, ok := ParseMCPControlDescriptor(meta); ok {
			t.Fatalf("case %d should be rejected", i)
		}
	}
}

func TestControlDescriptorsForToolsDedupesGroup(t *testing.T) {
	defs := []ToolDefinition{
		{Name: "replay_record_start", Meta: controlMetaFixture()},
		{Name: "replay_record_start_dup", Meta: controlMetaFixture()},
		{Name: "plain"},
	}
	got := ControlDescriptorsForTools(defs)
	if len(got) != 1 {
		t.Fatalf("expected one group, got %d", len(got))
	}
}
