package analyzer

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/daybeam/vortex/pkg/codeintel/types"
)

// indexImpactTestdata indexes the testdata/impact directory and returns the analyzer.
func indexImpactTestdata(t *testing.T) *GoAnalyzer {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("testdata", "impact"))
	if err != nil {
		t.Fatalf("abs path: %v", err)
	}
	a := NewGoAnalyzer(root)
	if err := a.Index(); err != nil {
		t.Fatalf("Index failed: %v", err)
	}
	return a
}

// TestImpact_Upstream_Direction (S3):
// Impact on Bottom with direction=upstream should find Mid (direct) and Top (indirect).
func TestImpact_Upstream_Direction(t *testing.T) {
	a := indexImpactTestdata(t)

	result, err := a.Impact(types.ImpactQuery{
		Symbol:    "Bottom",
		Direction: "upstream",
	})
	if err != nil {
		t.Fatalf("Impact failed: %v", err)
	}

	if result.Direction != "upstream" {
		t.Errorf("expected direction upstream, got %s", result.Direction)
	}

	if len(result.DirectCallers) != 1 {
		t.Fatalf("expected 1 direct caller (Mid), got %d: %v", len(result.DirectCallers), result.DirectCallers)
	}
	if result.DirectCallers[0].Name != "Mid" {
		t.Errorf("expected direct caller Mid, got %s", result.DirectCallers[0].Name)
	}

	if len(result.IndirectCallers) != 1 {
		t.Fatalf("expected 1 indirect caller (Top), got %d: %v", len(result.IndirectCallers), result.IndirectCallers)
	}
	if result.IndirectCallers[0].Name != "Top" {
		t.Errorf("expected indirect caller Top, got %s", result.IndirectCallers[0].Name)
	}
}

// TestImpact_Downstream_Direction (S3):
// Impact on Top with direction=downstream should find Mid (direct) and Bottom (indirect).
func TestImpact_Downstream_Direction(t *testing.T) {
	a := indexImpactTestdata(t)

	result, err := a.Impact(types.ImpactQuery{
		Symbol:    "Top",
		Direction: "downstream",
	})
	if err != nil {
		t.Fatalf("Impact failed: %v", err)
	}

	if result.Direction != "downstream" {
		t.Errorf("expected direction downstream, got %s", result.Direction)
	}

	if len(result.DirectCallers) != 1 {
		t.Fatalf("expected 1 direct callee (Mid), got %d: %v", len(result.DirectCallers), result.DirectCallers)
	}
	if result.DirectCallers[0].Name != "Mid" {
		t.Errorf("expected direct callee Mid, got %s", result.DirectCallers[0].Name)
	}

	if len(result.IndirectCallers) != 1 {
		t.Fatalf("expected 1 indirect callee (Bottom), got %d: %v", len(result.IndirectCallers), result.IndirectCallers)
	}
	if result.IndirectCallers[0].Name != "Bottom" {
		t.Errorf("expected indirect callee Bottom, got %s", result.IndirectCallers[0].Name)
	}
}

// TestImpact_Both_Direction (S3):
// Impact on Mid with direction=both should find Top (upstream) and Bottom (downstream).
func TestImpact_Both_Direction(t *testing.T) {
	a := indexImpactTestdata(t)

	result, err := a.Impact(types.ImpactQuery{
		Symbol:    "Mid",
		Direction: "both",
	})
	if err != nil {
		t.Fatalf("Impact failed: %v", err)
	}

	if result.Direction != "both" {
		t.Errorf("expected direction both, got %s", result.Direction)
	}

	// Both Top and Bottom are at hop 1 (direct)
	if len(result.DirectCallers) != 2 {
		t.Fatalf("expected 2 direct (Top+Bottom), got %d: %v", len(result.DirectCallers), result.DirectCallers)
	}

	names := make(map[string]bool)
	for _, s := range result.DirectCallers {
		names[s.Name] = true
	}
	if !names["Top"] {
		t.Errorf("expected Top in direct callers, got %v", names)
	}
	if !names["Bottom"] {
		t.Errorf("expected Bottom in direct callers, got %v", names)
	}
}

// TestImpact_DefaultDirection_Upstream (S3):
// Without specifying direction, Impact should default to upstream.
func TestImpact_DefaultDirection_Upstream(t *testing.T) {
	a := indexImpactTestdata(t)

	result, err := a.Impact(types.ImpactQuery{
		Symbol: "Bottom",
	})
	if err != nil {
		t.Fatalf("Impact failed: %v", err)
	}

	if result.Direction != "upstream" {
		t.Errorf("expected default direction upstream, got %s", result.Direction)
	}
}

// TestImpact_Truncation_MaxNodes (S3):
// With MaxNodes=2, BFS should truncate after finding 1 neighbor beyond start.
func TestImpact_Truncation_MaxNodes(t *testing.T) {
	a := indexImpactTestdata(t)

	result, err := a.Impact(types.ImpactQuery{
		Symbol:    "Bottom",
		Direction: "upstream",
		Budget:    types.Budget{MaxNodes: 2},
	})
	if err != nil {
		t.Fatalf("Impact failed: %v", err)
	}

	if !result.Truncated {
		t.Error("expected Truncated=true with MaxNodes=2")
	}
	if result.DepthReached != 1 {
		t.Errorf("expected DepthReached=1, got %d", result.DepthReached)
	}
}

// TestImpact_Truncation_MaxDepth1 (S3):
// With MaxDepth=1, BFS should only find direct callers, not indirect.
func TestImpact_Truncation_MaxDepth1(t *testing.T) {
	a := indexImpactTestdata(t)

	result, err := a.Impact(types.ImpactQuery{
		Symbol:    "Bottom",
		Direction: "upstream",
		Budget:    types.Budget{MaxDepth: 1},
	})
	if err != nil {
		t.Fatalf("Impact failed: %v", err)
	}

	if result.Truncated {
		t.Error("expected Truncated=false with MaxDepth=1 (chain fits within depth)")
	}
	if result.DepthReached != 1 {
		t.Errorf("expected DepthReached=1, got %d", result.DepthReached)
	}
	// Should only find Mid (direct), not Top (indirect at depth 2)
	if len(result.DirectCallers) != 1 {
		t.Errorf("expected 1 direct caller, got %d", len(result.DirectCallers))
	}
	if len(result.IndirectCallers) != 0 {
		t.Errorf("expected 0 indirect callers with MaxDepth=1, got %d", len(result.IndirectCallers))
	}
}

// TestImpact_RiskBasis_Format (S3):
// RiskBasis string should contain key severity breakdown information.
func TestImpact_RiskBasis_Format(t *testing.T) {
	a := indexImpactTestdata(t)

	result, err := a.Impact(types.ImpactQuery{
		Symbol: "Target",
	})
	if err != nil {
		t.Fatalf("Impact failed: %v", err)
	}

	if result.RiskBasis == "" {
		t.Fatal("expected non-empty RiskBasis")
	}
	if !strings.Contains(result.RiskBasis, "direct=") {
		t.Errorf("RiskBasis should contain 'direct=', got: %s", result.RiskBasis)
	}
	if !strings.Contains(result.RiskBasis, "severity=") {
		t.Errorf("RiskBasis should contain 'severity=', got: %s", result.RiskBasis)
	}
}

// TestImpact_UnresolvedCalls_Field (S3):
// UnresolvedCalls field should be present (0 for this fixture — no function values).
func TestImpact_UnresolvedCalls_Field(t *testing.T) {
	a := indexImpactTestdata(t)

	result, err := a.Impact(types.ImpactQuery{
		Symbol: "Target",
	})
	if err != nil {
		t.Fatalf("Impact failed: %v", err)
	}

	// Fixture has no function-value calls, so unresolved should be 0
	if result.UnresolvedCalls != 0 {
		t.Errorf("expected 0 unresolved calls in impact fixture, got %d", result.UnresolvedCalls)
	}
}

// TestImpact_AffectedFiles_Collected (S3):
// AffectedFiles should contain files of all discovered callers.
func TestImpact_AffectedFiles_Collected(t *testing.T) {
	a := indexImpactTestdata(t)

	result, err := a.Impact(types.ImpactQuery{
		Symbol:    "Bottom",
		Direction: "upstream",
	})
	if err != nil {
		t.Fatalf("Impact failed: %v", err)
	}

	if len(result.AffectedFiles) == 0 {
		t.Fatal("expected non-empty AffectedFiles")
	}
	// All affected files should end with impact.go
	for _, f := range result.AffectedFiles {
		if !strings.HasSuffix(f, "impact.go") {
			t.Errorf("expected file ending with impact.go, got %s", f)
		}
	}
}

// TestImpactAnalysis_Legacy_Wrapper (S3 backward compat):
// ImpactAnalysis should produce same results as Impact with default params.
func TestImpactAnalysis_Legacy_Wrapper(t *testing.T) {
	a := indexImpactTestdata(t)

	result, err := a.ImpactAnalysis("Bottom", "")
	if err != nil {
		t.Fatalf("ImpactAnalysis failed: %v", err)
	}

	// Legacy wrapper should default to upstream
	if result.Direction != "upstream" {
		t.Errorf("expected default direction upstream, got %s", result.Direction)
	}
	// Should find Mid as direct caller
	if len(result.DirectCallers) != 1 {
		t.Fatalf("expected 1 direct caller, got %d", len(result.DirectCallers))
	}
	if result.DirectCallers[0].Name != "Mid" {
		t.Errorf("expected direct caller Mid, got %s", result.DirectCallers[0].Name)
	}
}

// TestImpact_NonExistentSymbol (S3 edge case):
// Impact on a non-existent symbol should return an error.
func TestImpact_NonExistentSymbol(t *testing.T) {
	a := indexImpactTestdata(t)

	_, err := a.Impact(types.ImpactQuery{
		Symbol: "DoesNotExist",
	})
	if err == nil {
		t.Fatal("expected error for non-existent symbol")
	}
}
