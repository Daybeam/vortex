package analyzer

import (
	"go/ast"
	"go/types"
)

// GraphEdge represents a single edge in the call graph, keyed by types.Object
// pointers for both caller and callee. This enables O(1) lookup instead of
// O(files×symbols) AST traversal per query.
type GraphEdge struct {
	Caller types.Object // nil for package-level init
	Callee types.Object
	File   string
	Line   int
	Col    int
}

// callGraph is the object-keyed edge table built once during indexing.
// It stores forward edges (out: who I call) and reverse edges (in: who calls me).
// The unresolved counter tracks statically unresolvable calls (function values,
// closures, reflection) — these are not silently dropped but counted for
// observability (S5 will wire them into responses and obs events).
type callGraph struct {
	out        map[types.Object][]GraphEdge // forward: caller → callees
	in         map[types.Object][]GraphEdge // reverse: callee → callers
	unresolved int                          // count of unresolvable call sites
}

func newCallGraph() *callGraph {
	return &callGraph{
		out: make(map[types.Object][]GraphEdge),
		in:  make(map[types.Object][]GraphEdge),
	}
}

// buildCallGraph constructs the call graph by traversing all indexed packages.
// Must be called under a.mu write lock (modifies a.graph).
func (a *GoAnalyzer) buildCallGraph() {
	g := newCallGraph()
	for _, pkg := range a.packages {
		for _, f := range pkg.files {
			ast.Inspect(f, func(n ast.Node) bool {
				fd, ok := n.(*ast.FuncDecl)
				if !ok {
					return true
				}
				callerObj := pkg.info.Defs[fd.Name]
				if callerObj == nil {
					return true
				}
				ast.Inspect(fd.Body, func(inner ast.Node) bool {
					call, ok := inner.(*ast.CallExpr)
					if !ok {
						return true
					}
					calleeObj := callCalleeObject(call, pkg)
					if calleeObj == nil {
						// Function value, closure, or other unresolvable call.
						// Not silently dropped — counted for S5 observability.
						g.unresolved++
						return true
					}
					pos := a.fset.Position(call.Pos())
					edge := GraphEdge{
						Caller: callerObj,
						Callee: calleeObj,
						File:   pos.Filename,
						Line:   pos.Line,
						Col:    pos.Column,
					}
					g.out[callerObj] = append(g.out[callerObj], edge)
					g.in[calleeObj] = append(g.in[calleeObj], edge)
					return true
				})
				return true
			})
		}
	}
	a.graph = g
}

// bfs traverses the call graph from start in the given direction.
// Returns visited nodes mapped to their hop distance from start,
// whether the traversal was truncated by budget limits, and the
// maximum depth actually reached.
//
// direction: "upstream" follows in-edges (who calls me),
// "downstream" follows out-edges (who I call).
func (g *callGraph) bfs(start types.Object, direction string, maxDepth, maxNodes int) (map[types.Object]int, bool, int) {
	visited := map[types.Object]int{start: 0}
	currentLevel := []types.Object{start}
	depthReached := 0
	nodeCount := 1

	for depth := 1; depth <= maxDepth && len(currentLevel) > 0; depth++ {
		var nextLevel []types.Object
		for _, node := range currentLevel {
			var edges []GraphEdge
			if direction == "upstream" {
				edges = g.in[node]
			} else {
				edges = g.out[node]
			}
			for _, edge := range edges {
				var neighbor types.Object
				if direction == "upstream" {
					neighbor = edge.Caller
				} else {
					neighbor = edge.Callee
				}
				if _, seen := visited[neighbor]; !seen {
					visited[neighbor] = depth
					nextLevel = append(nextLevel, neighbor)
					nodeCount++
					if nodeCount >= maxNodes {
						return visited, true, depth
					}
				}
			}
		}
		currentLevel = nextLevel
		if len(currentLevel) > 0 {
			depthReached = depth
		}
	}
	return visited, false, depthReached
}
