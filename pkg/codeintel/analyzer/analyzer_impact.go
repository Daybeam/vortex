package analyzer

import (
	"fmt"
	"go/ast"
	"go/types"
	"strings"

	t "github.com/daybeam/vortex/pkg/codeintel/types"
)

// Impact and trace analysis: the graph traversals that answer "what breaks if
// this changes" (Impact/Trace) plus the AST/type helper layer they are built
// on (objectToSymbol, findDocComment, findSymbolByExpr, exprName,
// callCalleeObject).
//
// Split out of analyzer.go, which keeps indexing and the direct lookups. These
// are the only functions that walk beyond one symbol, and they share the
// budget/truncation rules, so they belong in one place.
// Impact performs budget-aware BFS impact analysis with configurable direction.
// It replaces the legacy 2-level hardcoded BFS with a graph-based traversal
// that respects MaxDepth/MaxNodes budgets and reports truncation.
func (a *GoAnalyzer) Impact(q t.ImpactQuery) (*t.ImpactResult, error) {
	a.mu.RLock()

	if a.graph == nil {
		a.mu.RUnlock()
		return nil, fmt.Errorf("not indexed")
	}

	target := a.findTargetObject(q.Symbol, q.File)
	if target == nil {
		a.mu.RUnlock()
		return nil, fmt.Errorf("symbol %q not found", q.Symbol)
	}

	// Apply budget defaults
	maxDepth := q.Budget.MaxDepth
	if maxDepth <= 0 {
		maxDepth = 6
	}
	maxNodes := q.Budget.MaxNodes
	if maxNodes <= 0 {
		maxNodes = 200
	}

	direction := q.Direction
	if direction == "" {
		direction = "upstream"
	}

	// BFS traversal
	var visited map[types.Object]int
	var truncated bool
	var depthReached int

	if direction == "both" {
		upVisited, upTrunc, upDepth := a.graph.bfs(target, "upstream", maxDepth, maxNodes)
		downVisited, downTrunc, downDepth := a.graph.bfs(target, "downstream", maxDepth, maxNodes)
		// Merge: downstream nodes use negative hop to distinguish direction
		visited = upVisited
		for obj, hop := range downVisited {
			if obj != target {
				if _, exists := visited[obj]; !exists {
					visited[obj] = -hop
				}
			}
		}
		truncated = upTrunc || downTrunc
		depthReached = upDepth
		if downDepth > depthReached {
			depthReached = downDepth
		}
	} else {
		visited, truncated, depthReached = a.graph.bfs(target, direction, maxDepth, maxNodes)
	}

	// Build direct/indirect lists and compute severity
	var direct, indirect []t.Symbol
	severity := 0.0
	for obj, hop := range visited {
		if obj == target {
			continue
		}
		sym, ok := a.objectToSymbol(obj, nil)
		if !ok {
			continue
		}
		absHop := hop
		if absHop < 0 {
			absHop = -absHop
		}
		if absHop == 1 {
			direct = append(direct, sym)
		} else {
			indirect = append(indirect, sym)
		}
		// severity: fan_in(node) / hop (1-hop weight=1, 2-hop=0.5, ...)
		fanIn := len(a.graph.in[obj])
		severity += float64(fanIn) / float64(absHop)
	}

	// Collect affected files
	fileSet := make(map[string]bool)
	for _, s := range direct {
		fileSet[s.File] = true
	}
	for _, s := range indirect {
		fileSet[s.File] = true
	}
	var affectedFiles []string
	for f := range fileSet {
		affectedFiles = append(affectedFiles, f)
	}

	// Risk level based on severity (not raw count)
	risk := "low"
	switch {
	case severity > 20:
		risk = "critical"
	case severity > 10:
		risk = "high"
	case severity > 3:
		risk = "medium"
	}

	// Check if target is interface (for implementors lookup after unlock)
	targetSym, _ := a.objectToSymbol(target, nil)
	isInterface := targetSym.Kind == t.KindInterface
	unresolved := a.graph.unresolved

	a.mu.RUnlock()

	result := &t.ImpactResult{
		TargetSymbol:    q.Symbol,
		DirectCallers:   direct,
		IndirectCallers: indirect,
		AffectedFiles:   affectedFiles,
		RiskLevel:       risk,
		Truncated:       truncated,
		Direction:       direction,
		DepthReached:    depthReached,
		RiskBasis: fmt.Sprintf(
			"direct=%d indirect=%d max_depth=%d severity=%.1f",
			len(direct), len(indirect), depthReached, severity,
		),
		UnresolvedCalls: unresolved,
	}

	// Interface implementors (outside lock — GetImplementors acquires its own)
	if isInterface {
		result.Implementors = a.GetImplementors(q.Symbol)
		if len(result.Implementors) > 5 {
			result.RiskLevel = "critical"
		}
	}

	return result, nil
}

// ImpactAnalysis is a legacy compatibility wrapper for Impact.
// It performs upstream-only analysis with default budget.
func (a *GoAnalyzer) ImpactAnalysis(symbolName string, file string) (*t.ImpactResult, error) {
	return a.Impact(t.ImpactQuery{
		Symbol: symbolName,
		File:   file,
	})
}

// findTargetObject finds a types.Object by name, optionally disambiguated by file suffix.
// Must be called under read lock.
func (a *GoAnalyzer) findTargetObject(name, file string) types.Object {
	for _, pkg := range a.packages {
		for ident, obj := range pkg.info.Defs {
			if obj == nil || ident.Name != name {
				continue
			}
			pos := a.fset.Position(obj.Pos())
			if file == "" || strings.HasSuffix(pos.Filename, file) {
				return obj
			}
		}
	}
	return nil
}

// Trace finds the shortest call path from one symbol to another.
// Returns three states: found (path exists), not found (no path),
// truncated (search exceeded MaxDepth, path may exist).
func (a *GoAnalyzer) Trace(q t.TraceQuery) (*t.TraceResult, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()

	if a.graph == nil {
		return nil, fmt.Errorf("not indexed")
	}

	from := a.findTargetObject(q.From, q.FromFile)
	if from == nil {
		return nil, fmt.Errorf("symbol %q not found", q.From)
	}
	to := a.findTargetObject(q.To, q.ToFile)
	if to == nil {
		return nil, fmt.Errorf("symbol %q not found", q.To)
	}

	// Same symbol — trivial path
	if from == to {
		sym, _ := a.objectToSymbol(from, nil)
		return &t.TraceResult{
			From:  q.From,
			To:    q.To,
			Found: true,
			Path: []t.TraceStep{{
				Symbol: sym.Name,
				File:   sym.File,
				Kind:   "start",
			}},
		}, nil
	}

	maxDepth := q.MaxDepth
	if maxDepth <= 0 {
		maxDepth = 6
	}

	// BFS from From (downstream) to find To
	visited := map[types.Object]int{from: 0}
	predecessor := map[types.Object]types.Object{}
	predEdge := map[types.Object]GraphEdge{}
	currentLevel := []types.Object{from}
	depthReached := 0
	found := false

	for depth := 1; depth <= maxDepth && len(currentLevel) > 0 && !found; depth++ {
		var nextLevel []types.Object
		for _, node := range currentLevel {
			for _, edge := range a.graph.out[node] {
				neighbor := edge.Callee
				if _, seen := visited[neighbor]; !seen {
					visited[neighbor] = depth
					predecessor[neighbor] = node
					predEdge[neighbor] = edge
					nextLevel = append(nextLevel, neighbor)
					if neighbor == to {
						found = true
						depthReached = depth
						break
					}
				}
			}
			if found {
				break
			}
		}
		if !found {
			currentLevel = nextLevel
			if len(currentLevel) > 0 {
				depthReached = depth
			}
		}
	}

	result := &t.TraceResult{
		From: q.From,
		To:   q.To,
	}

	if found {
		result.Found = true
		// Reconstruct path from To back to From
		var path []t.TraceStep
		current := to
		for current != from {
			edge := predEdge[current]
			sym, ok := a.objectToSymbol(current, nil)
			if ok {
				path = append([]t.TraceStep{{
					Symbol: sym.Name,
					File:   edge.File,
					Kind:   "call",
				}}, path...)
			}
			current = predecessor[current]
		}
		// Add From as the first step
		fromSym, _ := a.objectToSymbol(from, nil)
		if fromSym.Name != "" {
			path = append([]t.TraceStep{{
				Symbol: fromSym.Name,
				File:   fromSym.File,
				Kind:   "start",
			}}, path...)
		}
		result.Path = path
	} else if depthReached >= maxDepth {
		result.Truncated = true
	}

	return result, nil
}

// --- helpers ---

func (a *GoAnalyzer) objectToSymbol(obj types.Object, pkg *analyzedPkg) (t.Symbol, bool) {
	if obj == nil || obj.Pkg() == nil {
		return t.Symbol{}, false
	}
	pos := a.fset.Position(obj.Pos())
	sym := t.Symbol{
		Name:     obj.Name(),
		Package:  obj.Pkg().Path(),
		File:     pos.Filename,
		Line:     pos.Line,
		Exported: obj.Exported(),
	}

	switch o := obj.(type) {
	case *types.Func:
		sig := o.Type().(*types.Signature)
		if sig.Recv() != nil {
			sym.Kind = t.KindMethod
			sym.Receiver = sig.Recv().Type().String()
		} else {
			sym.Kind = t.KindFunction
		}
		sym.Signature = types.TypeString(o.Type(), nil)
	case *types.TypeName:
		underlying := o.Type().Underlying()
		switch underlying.(type) {
		case *types.Interface:
			sym.Kind = t.KindInterface
		case *types.Struct:
			sym.Kind = t.KindStruct
		default:
			sym.Kind = t.KindType
		}
		sym.Signature = types.TypeString(o.Type(), nil)
	case *types.Var:
		sym.Kind = t.KindVar
		sym.Signature = types.TypeString(o.Type(), nil)
	case *types.Const:
		sym.Kind = t.KindConst
		sym.Signature = types.TypeString(o.Type(), nil)
	default:
		return t.Symbol{}, false
	}

	// Attach doc comment (skip when pkg is nil — graph query path has no pkg context)
	if pkg != nil {
		sym.DocComment = a.findDocComment(obj, pkg)
	}
	return sym, true
}

func (a *GoAnalyzer) findDocComment(obj types.Object, pkg *analyzedPkg) string {
	pos := obj.Pos()
	for _, f := range pkg.files {
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Name.Pos() == pos && d.Doc != nil {
					return d.Doc.Text()
				}
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					switch s := spec.(type) {
					case *ast.TypeSpec:
						if s.Name.Pos() == pos {
							if s.Doc != nil {
								return s.Doc.Text()
							}
							if d.Doc != nil {
								return d.Doc.Text()
							}
						}
					case *ast.ValueSpec:
						for _, name := range s.Names {
							if name.Pos() == pos && s.Doc != nil {
								return s.Doc.Text()
							}
						}
					}
				}
			}
		}
	}
	return ""
}

func (a *GoAnalyzer) findSymbolByExpr(expr ast.Expr, pkg *analyzedPkg) []t.Symbol {
	var results []t.Symbol
	switch e := expr.(type) {
	case *ast.Ident:
		if obj := pkg.info.Uses[e]; obj != nil {
			if sym, ok := a.objectToSymbol(obj, pkg); ok {
				results = append(results, sym)
			}
		}
	case *ast.SelectorExpr:
		if obj := pkg.info.Uses[e.Sel]; obj != nil {
			if sym, ok := a.objectToSymbol(obj, pkg); ok {
				results = append(results, sym)
			}
		}
	}
	return results
}

func exprName(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		return exprName(e.X) + "." + e.Sel.Name
	}
	return ""
}

// callCalleeObject extracts the types.Object for the callee in a CallExpr,
// using info.Uses for object-identity resolution. Returns nil for
// function values, closures, and other non-statically-resolvable calls.
func callCalleeObject(call *ast.CallExpr, pkg *analyzedPkg) types.Object {
	switch fun := call.Fun.(type) {
	case *ast.Ident:
		return pkg.info.Uses[fun]
	case *ast.SelectorExpr:
		return pkg.info.Uses[fun.Sel]
	}
	return nil
}
