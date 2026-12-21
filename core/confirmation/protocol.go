package confirmation

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"github.com/daybeam/vortex/schemas"
)

func hashArgs(toolName string, args map[string]any) string {
	data, _ := json.Marshal(args)
	h := sha256.Sum256([]byte(toolName + ":" + string(data)))
	return hex.EncodeToString(h[:16])
}

func DetectInputRequired(result any, toolName, mcpID string, args map[string]any) *schemas.ConfirmationContext {
	m, ok := result.(map[string]any)
	if !ok {
		return nil
	}

	meta, _ := m["_meta"].(map[string]any)
	if meta == nil {
		return nil
	}

	var elicit map[string]any
	if v, ok := meta["io.modelcontextprotocol/elicitation"].(map[string]any); ok {
		elicit = v
	} else if v, ok := meta["elicitation"].(map[string]any); ok {
		elicit = v
	}
	if elicit == nil {
		return nil
	}

	argsHash := hashArgs(toolName, args)
	cc := &schemas.ConfirmationContext{
		ToolName:  toolName,
		MCPID:     mcpID,
		ArgsHash:  argsHash,
		Template:  "elicitation",
		Risk:      "high",
		Arguments: args,
	}

	if msg, ok := elicit["message"].(string); ok {
		cc.Subject = msg
	}

	if schema, ok := elicit["requestedSchema"].(map[string]any); ok {
		if props, ok := schema["properties"].(map[string]any); ok {
			for _, v := range props {
				if field, ok := v.(map[string]any); ok {
					if title, ok := field["title"].(string); ok {
						if cc.Subject == "" {
							cc.Subject = title
						}
						break
					}
				}
			}
		}
	}

	return cc
}

func HostApprovalMeta() map[string]any {
	return map[string]any{
		"io.orchestrator/host-approval": map[string]any{
			"version":    1,
			"guarantees": "blocking-human-approval-before-side-effect",
			"receipt":    "signed-nonce-bound-to-args-hash",
		},
	}
}

func MarshalToolCallParams(toolName string, args map[string]any) map[string]any {
	return map[string]any{
		"name":      toolName,
		"arguments": args,
		"_meta":     HostApprovalMeta(),
	}
}

func InitCapabilities() map[string]any {
	return map[string]any{
		"io.modelcontextprotocol/clientCapabilities": map[string]any{
			"elicitation": map[string]any{
				"form": map[string]any{},
				"url":  map[string]any{},
			},
			"extensions": map[string]any{
				"io.modelcontextprotocol/tasks": map[string]any{},
			},
		},
		"io.orchestrator/host-approval": map[string]any{
			"version":    1,
			"guarantees": "blocking-human-approval-before-side-effect",
			"receipt":    "signed-nonce-bound-to-args-hash",
		},
	}
}

func InitParamsJSON(protocolVersion string) map[string]any {
	return map[string]any{
		"protocolVersion": protocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "orchestrator-mcp-go", "version": "1.0.0"},
		"_meta":           InitCapabilities(),
	}
}

var _ = json.Marshal
