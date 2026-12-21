package core

import (
	"encoding/json"
	"strings"
	"testing"
)

// L2-1: tools/list _meta is host-side metadata. It must survive discovery for
// slot/catalog/control consumers, while the confirmation descriptor remains
// parsed into its typed field. Providers only map name/description/input_schema,
// so this passthrough never reaches the model.
func TestParseToolMeta_CopiesObjectsAndRejectsOtherShapes(t *testing.T) {
	raw := map[string]any{"_meta": map[string]any{"x-extra": "kept"}}
	meta := parseToolMeta(raw)
	if meta == nil || meta["x-extra"] != "kept" {
		t.Fatalf("meta not copied: %#v", meta)
	}

	// The top-level map is a copy; later consumers cannot mutate the raw entry.
	meta["new"] = true
	rawMeta, _ := raw["_meta"].(map[string]any)
	if _, ok := rawMeta["new"]; ok {
		t.Fatal("parseToolMeta must copy the top-level map")
	}

	for name, entry := range map[string]map[string]any{
		"absent": {},
		"nil":    {"_meta": nil},
		"string": {"_meta": "not-an-object"},
		"empty":  {"_meta": map[string]any{}},
	} {
		if got := parseToolMeta(entry); got != nil {
			t.Errorf("%s: want nil, got %#v", name, got)
		}
	}
}

func TestParseToolsListResponse_PassesThroughMetaAndKeepsConfirmation(t *testing.T) {
	rawMeta := map[string]any{
		"io.orchestrator/confirmation": map[string]any{
			"template":              "destructive_action",
			"requires_confirmation": "always",
		},
		"io.orchestrator/catalog": map[string]any{
			"version": float64(1),
			"items":   []any{"card", "table"},
		},
	}
	toolsRaw := []any{
		map[string]any{
			"name":        "drop_table",
			"description": "drop a table",
			"inputSchema": map[string]any{"type": "object"},
			"_meta":       rawMeta,
		},
		map[string]any{
			"name":        "plain_read",
			"description": "read only",
		},
		map[string]any{
			"name":        "bad_meta",
			"description": "bad meta shape",
			"_meta":       "not-an-object",
		},
	}

	defs, names := parseToolsListResponse(toolsRaw, "test-mcp")
	if len(defs) != 3 || len(names) != 3 {
		t.Fatalf("want 3 defs/names, got %d/%d", len(defs), len(names))
	}

	if defs[0].Confirmation == nil || defs[0].Confirmation.Template != "destructive_action" {
		t.Fatalf("typed confirmation lost: %#v", defs[0].Confirmation)
	}
	if defs[0].Meta == nil {
		t.Fatal("_meta was not passed through")
	}
	if _, ok := defs[0].Meta["io.orchestrator/catalog"]; !ok {
		t.Fatalf("catalog entry missing from _meta: %#v", defs[0].Meta)
	}
	if defs[0].Meta["io.orchestrator/confirmation"] == nil {
		t.Fatal("_meta passthrough must keep the raw confirmation entry too")
	}

	if defs[1].Meta != nil {
		t.Fatalf("tool without _meta must stay nil: %#v", defs[1].Meta)
	}
	if defs[2].Meta != nil {
		t.Fatalf("non-object _meta must not be passed through: %#v", defs[2].Meta)
	}

	encoded, err := json.Marshal(defs[0])
	if err != nil {
		t.Fatalf("marshal tool definition: %v", err)
	}
	if !strings.Contains(string(encoded), `"_meta"`) {
		t.Fatalf("serialized tool definition lost _meta: %s", encoded)
	}
}
