package chat

import "testing"

func TestIsDecisionEventAcceptsBothNames(t *testing.T) {
	for _, name := range []string{EvDecisionNeeded, EvDecision} {
		if !IsDecisionEvent(name) {
			t.Errorf("IsDecisionEvent(%q) = false, want true", name)
		}
	}
	// The rest of the modality family stays unconsumed: P2-8 only enables
	// EvDecision.
	for _, name := range []string{EvSpeech, EvAction, EvArtifact, EvProgress, EvDelta, ""} {
		if IsDecisionEvent(name) {
			t.Errorf("IsDecisionEvent(%q) = true, want false", name)
		}
	}
}

func TestDecisionOptionsAcceptsBothShapes(t *testing.T) {
	cases := []struct {
		name string
		meta map[string]any
		want []string
	}{
		{"[]string", map[string]any{"options": []string{"approve", "reject"}}, []string{"approve", "reject"}},
		{"[]any after JSON round trip", map[string]any{"options": []any{"approve", "reject"}}, []string{"approve", "reject"}},
		{"[]any drops non-strings and blanks", map[string]any{"options": []any{"approve", 7, "", "reject"}}, []string{"approve", "reject"}},
		{"missing", map[string]any{}, nil},
		{"nil meta", nil, nil},
		{"wrong type", map[string]any{"options": "approve"}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := DecisionOptions(tc.meta)
			if len(got) != len(tc.want) {
				t.Fatalf("DecisionOptions = %v, want %v", got, tc.want)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Fatalf("DecisionOptions = %v, want %v", got, tc.want)
				}
			}
		})
	}
}

func TestDecisionDefault(t *testing.T) {
	if got := DecisionDefault(map[string]any{"default": "reject"}); got != "reject" {
		t.Fatalf("DecisionDefault = %q, want reject", got)
	}
	if got := DecisionDefault(map[string]any{"default": 1}); got != "" {
		t.Fatalf("non-string default must be ignored, got %q", got)
	}
	if got := DecisionDefault(nil); got != "" {
		t.Fatalf("nil meta must yield empty default, got %q", got)
	}
}
