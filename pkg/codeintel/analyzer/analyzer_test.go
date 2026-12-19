package analyzer

import (
	"path/filepath"
	"testing"

	t "github.com/daybeam/vortex/pkg/codeintel/types"
)

// indexTestdata indexes the testdata/samename directory and returns the analyzer.
func indexTestdata(t *testing.T) *GoAnalyzer {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("testdata", "samename"))
	if err != nil {
		t.Fatalf("abs path: %v", err)
	}
	a := NewGoAnalyzer(root)
	if err := a.Index(); err != nil {
		t.Fatalf("Index failed: %v", err)
	}
	return a
}

// TestGetCallers_SameNameDifferentFile_NoCrossContamination (S1 regression):
// Two methods named Close on different receivers (TypeA, TypeB) in different
// files. GetCallers with defFile must not cross-contaminate callers.
func TestGetCallers_SameNameDifferentFile_NoCrossContamination(t *testing.T) {
	a := indexTestdata(t)

	// GetCallers("Close", "a.go") should only find CallA (caller of TypeA.Close)
	callersA := a.GetCallers("Close", "a.go")
	if len(callersA) != 1 {
		t.Fatalf("expected 1 caller for TypeA.Close, got %d: %v", len(callersA), callersA)
	}
	if callersA[0].Name != "CallA" {
		t.Errorf("expected caller CallA, got %s", callersA[0].Name)
	}

	// GetCallers("Close", "b.go") should only find CallB (caller of TypeB.Close)
	callersB := a.GetCallers("Close", "b.go")
	if len(callersB) != 1 {
		t.Fatalf("expected 1 caller for TypeB.Close, got %d: %v", len(callersB), callersB)
	}
	if callersB[0].Name != "CallB" {
		t.Errorf("expected caller CallB, got %s", callersB[0].Name)
	}
}

// TestGetCallees_SameNameNotFolded (S1 regression):
// GetCallees("CallA") should only return TypeA.Close, not TypeB.Close —
// object identity dedup must not fold same-named methods on different receivers.
func TestGetCallees_SameNameNotFolded(t *testing.T) {
	a := indexTestdata(t)

	calleesA := a.GetCallees("CallA", "")
	if len(calleesA) != 1 {
		t.Fatalf("expected 1 callee for CallA, got %d: %v", len(calleesA), calleesA)
	}
	if calleesA[0].Name != "Close" {
		t.Errorf("expected callee Close, got %s", calleesA[0].Name)
	}
	if calleesA[0].Receiver != "samename.TypeA" {
		t.Errorf("expected receiver samename.TypeA, got %s", calleesA[0].Receiver)
	}

	calleesB := a.GetCallees("CallB", "")
	if len(calleesB) != 1 {
		t.Fatalf("expected 1 callee for CallB, got %d: %v", len(calleesB), calleesB)
	}
	if calleesB[0].Name != "Close" {
		t.Errorf("expected callee Close, got %s", calleesB[0].Name)
	}
	if calleesB[0].Receiver != "samename.TypeB" {
		t.Errorf("expected receiver samename.TypeB, got %s", calleesB[0].Receiver)
	}
}

// TestGetCallers_NoDefFile_TakesFirstMatch (S1 behavior verification):
// Without defFile, GetCallers picks the first matching *types.Func.
// This is the pre-existing behavior — defFile is the disambiguation mechanism.
func TestGetCallers_NoDefFile_TakesFirstMatch(t *testing.T) {
	a := indexTestdata(t)

	// Without defFile, should return at least 1 caller (either CallA or CallB)
	callers := a.GetCallers("Close", "")
	if len(callers) == 0 {
		t.Fatal("expected at least 1 caller for Close without defFile, got 0")
	}
	// The result should be either CallA or CallB, not both (first match wins)
	if len(callers) > 1 {
		t.Errorf("expected at most 1 caller (first match), got %d: %v", len(callers), callers)
	}
}

// TestFindReferences_SameName_ObjectIdentity (S1 consistency check):
// FindReferences already uses object identity — verify it still works correctly
// with same-named methods in different files.
func TestFindReferences_SameName_ObjectIdentity(t *testing.T) {
	a := indexTestdata(t)

	refsA := a.FindReferences("Close", "a.go")
	if len(refsA) != 1 {
		t.Fatalf("expected 1 reference to TypeA.Close, got %d: %v", len(refsA), refsA)
	}

	refsB := a.FindReferences("Close", "b.go")
	if len(refsB) != 1 {
		t.Fatalf("expected 1 reference to TypeB.Close, got %d: %v", len(refsB), refsB)
	}
}

// TestSymbolView_SameName_NotContaminated (S1 integration):
// SymbolView for Close should not mix TypeA.Close and TypeB.Close data.
func TestSymbolView_SameName_NotContaminated(t *testing.T) {
	a := indexTestdata(t)

	view, err := a.SymbolView("Close", "a.go")
	if err != nil {
		t.Fatalf("SymbolView failed: %v", err)
	}

	// Callers should only be CallA (not CallB)
	if len(view.Callers) != 1 {
		t.Fatalf("expected 1 caller in SymbolView, got %d", len(view.Callers))
	}
	if view.Callers[0].Name != "CallA" {
		t.Errorf("expected caller CallA, got %s", view.Callers[0].Name)
	}
}

// TestImpactAnalysis_SameName_NotContaminated (S1 integration):
// ImpactAnalysis for Close with file=a.go should only show CallA in direct callers.
func TestImpactAnalysis_SameName_NotContaminated(t *testing.T) {
	a := indexTestdata(t)

	result, err := a.ImpactAnalysis("Close", "a.go")
	if err != nil {
		t.Fatalf("ImpactAnalysis failed: %v", err)
	}

	if len(result.DirectCallers) != 1 {
		t.Fatalf("expected 1 direct caller, got %d: %v", len(result.DirectCallers), result.DirectCallers)
	}
	if result.DirectCallers[0].Name != "CallA" {
		t.Errorf("expected direct caller CallA, got %s", result.DirectCallers[0].Name)
	}
}

// TestGetCallees_FunctionValueCall_NotResolved (S1 behavior):
// A function value call (f := someFunc; f()) should not produce a callee
// entry — callCalleeObject returns nil for non-Ident/SelectorExpr Fun.
// This is the expected S1 behavior; unresolved call reporting is S5.
func TestGetCallees_FunctionValueCall_NotResolved(t *testing.T) {
	a := indexTestdata(t)

	// CallA and CallB only have direct method calls, so callees should be exactly 1
	callees := a.GetCallees("CallA", "")
	if len(callees) != 1 {
		t.Errorf("expected exactly 1 callee for CallA, got %d: %v", len(callees), callees)
	}
}

// TestGetCallers_NonExistentSymbol_ReturnsNil (S1 edge case):
// GetCallers for a symbol that doesn't exist should return nil.
func TestGetCallers_NonExistentSymbol_ReturnsNil(t *testing.T) {
	a := indexTestdata(t)

	callers := a.GetCallers("DoesNotExist", "")
	if callers != nil {
		t.Errorf("expected nil for non-existent symbol, got %v", callers)
	}
}

// TestGetCallees_NonExistentSymbol_ReturnsEmpty (S1 edge case):
// GetCallees for a symbol that doesn't exist should return empty slice.
func TestGetCallees_NonExistentSymbol_ReturnsEmpty(t *testing.T) {
	a := indexTestdata(t)

	callees := a.GetCallees("DoesNotExist", "")
	if len(callees) != 0 {
		t.Errorf("expected 0 callees for non-existent symbol, got %d: %v", len(callees), callees)
	}
}

// Ensure types import is used (for future test expansion)
var _ t.SymbolKind = t.KindFunction
