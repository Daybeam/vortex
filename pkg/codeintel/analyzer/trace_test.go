package analyzer

import (
	"testing"

	"github.com/daybeam/vortex/pkg/codeintel/types"
)

// TestTrace_Found_Path (S4):
// Trace from Top to Bottom should find path [Top, Mid, Bottom].
func TestTrace_Found_Path(t *testing.T) {
	a := indexImpactTestdata(t)

	result, err := a.Trace(types.TraceQuery{
		From: "Top",
		To:   "Bottom",
	})
	if err != nil {
		t.Fatalf("Trace failed: %v", err)
	}

	if !result.Found {
		t.Fatal("expected Found=true")
	}
	if result.Truncated {
		t.Error("expected Truncated=false")
	}

	if len(result.Path) != 3 {
		t.Fatalf("expected 3 steps in path, got %d: %v", len(result.Path), result.Path)
	}

	// Path should be Top → Mid → Bottom
	if result.Path[0].Symbol != "Top" {
		t.Errorf("expected path[0]=Top, got %s", result.Path[0].Symbol)
	}
	if result.Path[1].Symbol != "Mid" {
		t.Errorf("expected path[1]=Mid, got %s", result.Path[1].Symbol)
	}
	if result.Path[2].Symbol != "Bottom" {
		t.Errorf("expected path[2]=Bottom, got %s", result.Path[2].Symbol)
	}

	// First step should have Kind="start"
	if result.Path[0].Kind != "start" {
		t.Errorf("expected path[0].Kind=start, got %s", result.Path[0].Kind)
	}
	// Subsequent steps should have Kind="call"
	if result.Path[1].Kind != "call" {
		t.Errorf("expected path[1].Kind=call, got %s", result.Path[1].Kind)
	}
	if result.Path[2].Kind != "call" {
		t.Errorf("expected path[2].Kind=call, got %s", result.Path[2].Kind)
	}
}

// TestTrace_NoPath (S4):
// Trace from Bottom to Top should find no path (Bottom doesn't call Top).
func TestTrace_NoPath(t *testing.T) {
	a := indexImpactTestdata(t)

	result, err := a.Trace(types.TraceQuery{
		From: "Bottom",
		To:   "Top",
	})
	if err != nil {
		t.Fatalf("Trace failed: %v", err)
	}

	if result.Found {
		t.Error("expected Found=false (no path from Bottom to Top)")
	}
	if result.Truncated {
		t.Error("expected Truncated=false (all reachable nodes explored)")
	}
}

// TestTrace_Truncated (S4):
// Trace from Top to Bottom with MaxDepth=1 should be truncated
// (Top can only reach Mid at depth 1, Bottom is at depth 2).
func TestTrace_Truncated(t *testing.T) {
	a := indexImpactTestdata(t)

	result, err := a.Trace(types.TraceQuery{
		From:     "Top",
		To:       "Bottom",
		MaxDepth: 1,
	})
	if err != nil {
		t.Fatalf("Trace failed: %v", err)
	}

	if result.Found {
		t.Error("expected Found=false (Bottom is beyond MaxDepth=1)")
	}
	if !result.Truncated {
		t.Error("expected Truncated=true (search exceeded MaxDepth)")
	}
}

// TestTrace_SameSymbol (S4 edge case):
// Trace from a symbol to itself should return a trivial path.
func TestTrace_SameSymbol(t *testing.T) {
	a := indexImpactTestdata(t)

	result, err := a.Trace(types.TraceQuery{
		From: "Top",
		To:   "Top",
	})
	if err != nil {
		t.Fatalf("Trace failed: %v", err)
	}

	if !result.Found {
		t.Fatal("expected Found=true for same symbol")
	}
	if len(result.Path) != 1 {
		t.Fatalf("expected 1 step in path, got %d", len(result.Path))
	}
	if result.Path[0].Symbol != "Top" {
		t.Errorf("expected path[0]=Top, got %s", result.Path[0].Symbol)
	}
	if result.Path[0].Kind != "start" {
		t.Errorf("expected Kind=start, got %s", result.Path[0].Kind)
	}
}

// TestTrace_NonExistentFrom (S4 edge case):
// Trace with non-existent From symbol should return error.
func TestTrace_NonExistentFrom(t *testing.T) {
	a := indexImpactTestdata(t)

	_, err := a.Trace(types.TraceQuery{
		From: "DoesNotExist",
		To:   "Top",
	})
	if err == nil {
		t.Fatal("expected error for non-existent From symbol")
	}
}

// TestTrace_NonExistentTo (S4 edge case):
// Trace with non-existent To symbol should return error.
func TestTrace_NonExistentTo(t *testing.T) {
	a := indexImpactTestdata(t)

	_, err := a.Trace(types.TraceQuery{
		From: "Top",
		To:   "DoesNotExist",
	})
	if err == nil {
		t.Fatal("expected error for non-existent To symbol")
	}
}

// TestTrace_DefaultMaxDepth (S4):
// Without specifying MaxDepth, default of 6 should be used.
// The chain Top→Mid→Bottom is only 2 hops, so it should be found.
func TestTrace_DefaultMaxDepth(t *testing.T) {
	a := indexImpactTestdata(t)

	result, err := a.Trace(types.TraceQuery{
		From: "Top",
		To:   "Bottom",
	})
	if err != nil {
		t.Fatalf("Trace failed: %v", err)
	}

	if !result.Found {
		t.Fatal("expected Found=true with default MaxDepth")
	}
}

// TestTrace_FanInPath (S4):
// Trace from Caller1 to Target should find path [Caller1, Target].
func TestTrace_FanInPath(t *testing.T) {
	a := indexImpactTestdata(t)

	result, err := a.Trace(types.TraceQuery{
		From: "Caller1",
		To:   "Target",
	})
	if err != nil {
		t.Fatalf("Trace failed: %v", err)
	}

	if !result.Found {
		t.Fatal("expected Found=true")
	}
	if len(result.Path) != 2 {
		t.Fatalf("expected 2 steps, got %d", len(result.Path))
	}
	if result.Path[0].Symbol != "Caller1" {
		t.Errorf("expected path[0]=Caller1, got %s", result.Path[0].Symbol)
	}
	if result.Path[1].Symbol != "Target" {
		t.Errorf("expected path[1]=Target, got %s", result.Path[1].Symbol)
	}
}
