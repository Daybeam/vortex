package core

import "encoding/json"

func truncatePromptForEvent(m map[string]any, maxBytes int) string {
	if b, err := json.Marshal(m); err == nil && len(b) <= maxBytes {
		return string(b)
	}
	for maxFieldRunes := 4096; maxFieldRunes >= 64; maxFieldRunes /= 2 {
		truncated := truncateMapStrings(m, maxFieldRunes)
		if b, err := json.Marshal(truncated); err == nil && len(b) <= maxBytes {
			return string(b)
		}
	}
	summary := map[string]any{"_truncated": true}
	for k := range m {
		summary[k] = "(truncated)"
	}
	b, _ := json.Marshal(summary)
	return string(b)
}

func truncateMapStrings(v any, maxRunes int) any {
	switch val := v.(type) {
	case string:
		r := []rune(val)
		if len(r) <= maxRunes {
			return val
		}
		return string(r[:maxRunes]) + "...(truncated)"
	case map[string]any:
		result := make(map[string]any, len(val))
		for k, v2 := range val {
			result[k] = truncateMapStrings(v2, maxRunes)
		}
		return result
	case []any:
		result := make([]any, len(val))
		for i, v2 := range val {
			result[i] = truncateMapStrings(v2, maxRunes)
		}
		return result
	default:
		return v
	}
}
