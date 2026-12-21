package core

// v1.5 credential red line (Part 3 §6.2): B-class forms collect non-sensitive
// parameters only. Credentials must use the write-only channel
// (host UI → POST /api/credentials/:provider → CLI/keyring), never a decision
// payload. A form payload travels four hops: persisted decision → SSE →
// prompt → provider request body; egress redaction cannot fix an entry-time
// leak. This guard is the entry-time fail-fast.

import (
	"sort"
	"strings"
)

// decisionSecretFields returns the ResponseSchema property names that declare
// a credential-bearing field. A field is secret when its schema sets any of:
//
//	format: "password"
//	writeOnly: true
//	secret: true
//	x-secret: true
//
// The result is sorted so error messages and tests are deterministic.
func decisionSecretFields(schema map[string]any) []string {
	if len(schema) == 0 {
		return nil
	}
	props, ok := schema["properties"].(map[string]any)
	if !ok {
		return nil
	}
	var out []string
	for key, raw := range props {
		field, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if schemaFieldIsSecret(field) {
			out = append(out, key)
		}
	}
	sort.Strings(out)
	return out
}

func schemaFieldIsSecret(field map[string]any) bool {
	if v, ok := field["format"].(string); ok && strings.EqualFold(v, "password") {
		return true
	}
	if v, ok := field["writeOnly"].(bool); ok && v {
		return true
	}
	if v, ok := field["secret"].(bool); ok && v {
		return true
	}
	if v, ok := field["x-secret"].(bool); ok && v {
		return true
	}
	return false
}
