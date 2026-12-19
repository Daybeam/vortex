package confirmation

import (
	"testing"
)

func TestDetectInputRequired_WithElicitationMeta(t *testing.T) {
	result := map[string]any{
		"content": []map[string]any{
			{"type": "text", "text": "This operation requires confirmation."},
		},
		"_meta": map[string]any{
			"io.modelcontextprotocol/elicitation": map[string]any{
				"message": "Do you want to proceed with this destructive operation?",
				"requestedSchema": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"confirm": map[string]any{
							"type":    "boolean",
							"title":   "Confirm",
						"default": false,
						},
					},
				},
			},
		},
	}
	args := map[string]any{"table": "users"}
	cc := DetectInputRequired(result, "drop_table", "db-mcp", args)
	if cc == nil {
		t.Fatal("expected ConfirmationContext for InputRequiredResult")
	}
	if cc.ToolName != "drop_table" {
		t.Fatalf("expected tool_name drop_table, got %s", cc.ToolName)
	}
	if cc.MCPID != "db-mcp" {
		t.Fatalf("expected mcp_id db-mcp, got %s", cc.MCPID)
	}
	if cc.Template != "elicitation" {
		t.Fatalf("expected template elicitation, got %s", cc.Template)
	}
	if cc.Risk != "high" {
		t.Fatalf("expected risk high, got %s", cc.Risk)
	}
	if cc.ArgsHash == "" {
		t.Fatal("expected non-empty args_hash")
	}
	if cc.Subject != "Do you want to proceed with this destructive operation?" {
		t.Fatalf("expected subject from elicitation message, got %s", cc.Subject)
	}
}

func TestDetectInputRequired_WithFallbackElicitationKey(t *testing.T) {
	result := map[string]any{
		"_meta": map[string]any{
			"elicitation": map[string]any{
				"message": "Please confirm",
			},
		},
	}
	cc := DetectInputRequired(result, "send_email", "mail-mcp", nil)
	if cc == nil {
		t.Fatal("expected ConfirmationContext for fallback elicitation key")
	}
	if cc.Subject != "Please confirm" {
		t.Fatalf("expected subject 'Please confirm', got %s", cc.Subject)
	}
}

func TestDetectInputRequired_NormalResultReturnsNil(t *testing.T) {
	result := map[string]any{
		"content": []map[string]any{
			{"type": "text", "text": "Operation completed successfully."},
		},
	}
	cc := DetectInputRequired(result, "list_tables", "db-mcp", nil)
	if cc != nil {
		t.Fatal("normal result should return nil")
	}
}

func TestDetectInputRequired_NoMetaReturnsNil(t *testing.T) {
	result := map[string]any{
		"content": []map[string]any{
			{"type": "text", "text": "hello"},
		},
	}
	cc := DetectInputRequired(result, "list_tables", "db-mcp", nil)
	if cc != nil {
		t.Fatal("result without _meta should return nil")
	}
}

func TestDetectInputRequired_NonMapResultReturnsNil(t *testing.T) {
	cc := DetectInputRequired("some string result", "list_tables", "db-mcp", nil)
	if cc != nil {
		t.Fatal("non-map result should return nil")
	}
}

func TestDetectInputRequired_RequestedSchemaTitleFallback(t *testing.T) {
	result := map[string]any{
		"_meta": map[string]any{
			"io.modelcontextprotocol/elicitation": map[string]any{
				"requestedSchema": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"proceed": map[string]any{
							"type":  "boolean",
							"title": "Proceed with deletion?",
						},
					},
				},
			},
		},
	}
	cc := DetectInputRequired(result, "delete_file", "fs-mcp", nil)
	if cc == nil {
		t.Fatal("expected ConfirmationContext")
	}
	if cc.Subject != "Proceed with deletion?" {
		t.Fatalf("expected subject from schema title, got %s", cc.Subject)
	}
}



func TestHostApprovalMeta(t *testing.T) {
	meta := HostApprovalMeta()
	if meta == nil {
		t.Fatal("expected non-nil meta")
	}
	ha, ok := meta["io.orchestrator/host-approval"].(map[string]any)
	if !ok {
		t.Fatal("expected io.orchestrator/host-approval key")
	}
	if ha["version"] != 1 {
		t.Fatalf("expected version 1, got %v", ha["version"])
	}
	if ha["guarantees"] != "blocking-human-approval-before-side-effect" {
		t.Fatalf("unexpected guarantees: %v", ha["guarantees"])
	}
	if ha["receipt"] != "signed-nonce-bound-to-args-hash" {
		t.Fatalf("unexpected receipt: %G", ha["receipt"])
	}
}

func TestInitCapabilities(t *testing.T) {
	meta := InitCapabilities()
	if meta == nil {
		t.Fatal("expected non-nil meta")
	}
	cc, ok := meta["io.modelcontextprotocol/clientCapabilities"].(map[string]any)
	if !ok {
		t.Fatal("expected io.modelcontextprotocol/clientCapabilities key")
	}
	elicit, ok := cc["elicitation"].(map[string]any)
	if !ok {
		t.Fatal("expected elicitation capability")
	}
	if elicit["form"] == nil {
		t.Fatal("expected elicitation form capability")
	}
	if elicit["url"] == nil {
		t.Fatal("expected elicitation url capability")
	}
	ext, ok := cc["extensions"].(map[string]any)
	if !ok {
		t.Fatal("expected extensions capability")
	}
	if ext["io.modelcontextprotocol/tasks"] == nil {
		t.Fatal("expected tasks extension")
	}
	ha, ok := meta["io.orchestrator/host-approval"].(map[string]any)
	if !ok {
		t.Fatal("expected io.orchestrator/host-approval key")
	}
	if ha["version"] != 1 {
		t.Fatalf("expected version 1, got %v", ha["version"])
	}
}

func TestMarshalToolCallParams(t *testing.T) {
	args := map[string]any{"table": "users"}
	params := MarshalToolCallParams("drop_table", args)
	if params["name"] != "drop_table" {
		t.Fatalf("expected name drop_table, got %v", params["name"])
	}
	if params["arguments"] == nil {
		t.Fatal("expected non-nil arguments")
	}
	meta, ok := params["_meta"].(map[string]any)
	if !ok {
		t.Fatal("expected _meta in params")
	}
	if meta["io.orchestrator/host-approval"] == nil {
		t.Fatal("expected host-approval in _meta")
	}
}

func TestInitParamsJSON(t *testing.T) {
	params := InitParamsJSON("2025-03-26")
	if params["protocolVersion"] != "2025-03-26" {
		t.Fatalf("expected protocolVersion 2025-03-26, got %v", params["protocolVersion"])
	}
	meta, ok := params["_meta"].(map[string]any)
	if !ok {
		t.Fatal("expected _meta in init params")
	}
	if meta["io.modelcontextprotocol/clientCapabilities"] == nil {
		t.Fatal("expected clientCapabilities in _meta")
	}
	if meta["io.orchestrator/host-approval"] == nil {
		t.Fatal("expected host-approval in _meta")
	}
}
