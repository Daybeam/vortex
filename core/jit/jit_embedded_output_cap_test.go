package jit

import (
	"context"
	"strings"
	"testing"
	"time"
)

// H2 regression: cappedBuilder must stop appending after reaching the cap and
// must include a non-silent truncation marker in String().
func TestCappedBuilder_TruncationMarker(t *testing.T) {
	t.Parallel()

	var cb cappedBuilder
	// Write exactly cap bytes — should fit without truncation.
	cb.WriteString(strings.Repeat("A", embeddedOutputCap))
	if cb.dropped > 0 {
		t.Fatalf("expected no drops at exactly cap, got %d dropped", cb.dropped)
	}

	// Write one more byte — should trigger cap.
	cb.WriteString("X")
	if cb.dropped != 1 {
		t.Fatalf("expected 1 byte dropped, got %d", cb.dropped)
	}
	if !cb.capped {
		t.Fatal("expected capped flag to be true")
	}

	s := cb.String()
	if !strings.Contains(s, "[output capped:") {
		t.Fatalf("expected truncation marker in output, got: %q", s[len(s)-100:])
	}
}

// H2 regression: cappedBuilder with zero-value cap auto-initialises to
// embeddedOutputCap so `var cb cappedBuilder` works without a constructor.
func TestCappedBuilder_ZeroValueAutoInit(t *testing.T) {
	t.Parallel()

	var cb cappedBuilder
	cb.WriteString("hello")
	if cb.written != 5 {
		t.Fatalf("expected 5 bytes written, got %d", cb.written)
	}
	if cb.cap != embeddedOutputCap {
		t.Fatalf("expected cap auto-init to %d, got %d", embeddedOutputCap, cb.cap)
	}
}

// H2 regression: embedded JS execution with large console output must return
// a SummarizeOutput-processed result, not the raw multi-MB string.
func TestEmbeddedRunner_JSOutputGating(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Generate ~2 KB of console output — above the SummarizeOutput threshold
	// for structured content (2 KB) but below the cappedBuilder cap (1 MB).
	// SummarizeOutput should detect it as plain text and apply its 8 KB gate,
	// which 2 KB passes — so we verify the output is returned intact.
	res, err := EmbeddedRunner(ctx, "js", `
		var s = "";
		for (var i = 0; i < 200; i++) s += "line " + i + "\n";
		console.log(s);
	`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(res.Stdout, "line 0") {
		t.Errorf("expected 'line 0' in stdout, got: %q", res.Stdout[:min(100, len(res.Stdout))])
	}
}

// H2 regression: embedded JS execution with a very large result object must
// have the result gated through SummarizeOutput (replaced with a summary
// string when JSON exceeds the threshold).
func TestEmbeddedRunner_JSResultGating(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Create a result object whose JSON representation exceeds 8 KB.
	res, err := EmbeddedRunner(ctx, "js", `
		var arr = [];
		for (var i = 0; i < 2000; i++) arr.push({id: i, name: "item_" + i, value: i * 2});
		arr;
	`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// gateResult replaces large results with a SummarizeOutput string.
	// The summary should contain "[JSON Summary:" marker.
	resultStr, ok := res.Result.(string)
	if !ok {
		t.Fatalf("expected gated result to be string, got %T: %#v", res.Result, res.Result)
	}
	if !strings.Contains(resultStr, "[JSON Summary:") {
		t.Errorf("expected JSON summary marker in gated result, got: %q", resultStr[:min(100, len(resultStr))])
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
