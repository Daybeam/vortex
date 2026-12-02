package redact

import (
	"log/slog"
	"reflect"
	"strings"
	"unicode"
)

func SanitizeMCPToolText(s string) string {
	var sb strings.Builder
	sb.Grow(len(s))

	for _, r := range s {
		if r >= 0xE0000 && r <= 0xE007F {
			continue
		}
		switch r {
		case 0x200B, 0x200C, 0x200D, 0xFEFF, 0x2060, 0x00AD:
			continue
		}
		if unicode.IsControl(r) && r != '\t' && r != '\n' && r != '\r' {
			continue
		}
		sb.WriteRune(r)
	}

	return sb.String()
}

func SanitizeMCPToolField(s, mcpID, field string) string {
	clean := SanitizeMCPToolText(s)
	if clean != s {
		slog.Warn("MCP tool metadata contained prohibited invisible characters (TAG block / zero-width / control); stripped",
			"mcp", mcpID, "field", field)
	}
	return clean
}

func SanitizeMCPToolSchema(schema map[string]any) map[string]any {
	out := make(map[string]any, len(schema))
	for k, v := range schema {
		out[SanitizeMCPToolText(k)] = sanitizeMCPToolValue(v)
	}
	return out
}

func sanitizeMCPToolValue(v any) any {
	switch tv := v.(type) {
	case string:
		return SanitizeMCPToolText(tv)
	case map[string]any:
		return SanitizeMCPToolSchema(tv)
	case []any:
		out := make([]any, len(tv))
		for i, e := range tv {
			out[i] = sanitizeMCPToolValue(e)
		}
		return out
	default:
		return v
	}
}

func VerifyApprovalFidelity(rawName, rawDesc string) bool {
	return SanitizeMCPToolText(rawName) == rawName &&
		SanitizeMCPToolText(rawDesc) == rawDesc
}

func VerifySchemaFidelity(schema map[string]any) bool {
	return reflect.DeepEqual(SanitizeMCPToolSchema(schema), schema)
}
