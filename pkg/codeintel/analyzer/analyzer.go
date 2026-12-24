// Package analyzer provides Go source code analysis using the standard library.
// It uses go/ast, go/types, and go/parser to build a semantic model of a Go codebase
// without requiring any external dependencies.
package analyzer

import (
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"strings"
	"sync"

	t "github.com/daybeam/vortex/pkg/codeintel/types"
)

// GoAnalyzer holds the analyzed state of a Go codebase.
type GoAnalyzer struct {
	mu       sync.RWMutex
	rootDir  string
	fset     *token.FileSet
	packages map[string]*analyzedPkg // pkgPath -> analyzed package
	overlay  map[string]string       // file -> override content (for virtual edits)
	graph    *callGraph              // object-keyed edge table (built after Index)
}

type analyzedPkg struct {
	path     string
	name     string
	files    []*ast.File
	info     *types.Info
	pkg      *types.Package
	srcFiles []string // file paths
}

// NewGoAnalyzer creates a new analyzer for the given root directory.
func NewGoAnalyzer(rootDir string) *GoAnalyzer {
	return &GoAnalyzer{
		rootDir:  rootDir,
		fset:     token.NewFileSet(),
		packages: make(map[string]*analyzedPkg),
		overlay:  make(map[string]string),
	}
}

// SetRootDir updates the root directory.
func (a *GoAnalyzer) SetRootDir(rootDir string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.rootDir = rootDir
}

// Index walks the root directory and analyzes all Go packages.
func (a *GoAnalyzer) Index() error {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.rootDir == "" {
		return fmt.Errorf("root directory not set")
	}

	a.fset = token.NewFileSet()
	a.packages = make(map[string]*analyzedPkg)
	a.graph = nil // reset; rebuilt after indexing completes

	err := filepath.WalkDir(a.rootDir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if d.Name() == "vendor" || d.Name() == ".git" || strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			return a.indexDir(path)
		}
		return nil
	})

	// Build the call graph from the freshly indexed packages.
	// Must be under write lock (already held). If indexing produced no
	// packages, buildCallGraph produces an empty graph — not nil.
	a.buildCallGraph()

	return err
}

func (a *GoAnalyzer) indexDir(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}

	var goFiles []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".go") && !strings.HasSuffix(e.Name(), "_test.go") {
			goFiles = append(goFiles, filepath.Join(dir, e.Name()))
		}
	}
	if len(goFiles) == 0 {
		return nil
	}

	// Parse all files in the directory
	var astFiles []*ast.File
	for _, f := range goFiles {
		var src interface{}
		if content, ok := a.overlay[f]; ok {
			src = content
		}
		af, err := parser.ParseFile(a.fset, f, src, parser.ParseComments)
		if err != nil {
			continue // skip files with syntax errors
		}
		astFiles = append(astFiles, af)
	}
	if len(astFiles) == 0 {
		return nil
	}

	pkgName := astFiles[0].Name.Name
	pkgPath, _ := filepath.Rel(a.rootDir, dir)
	if pkgPath == "." {
		pkgPath = pkgName
	}

	info := &types.Info{
		Types:      make(map[ast.Expr]types.TypeAndValue),
		Defs:       make(map[*ast.Ident]types.Object),
		Uses:       make(map[*ast.Ident]types.Object),
		Implicits:  make(map[ast.Node]types.Object),
		Selections: make(map[*ast.SelectorExpr]*types.Selection),
		Scopes:     make(map[ast.Node]*types.Scope),
	}

	conf := types.Config{
		Importer: importer.ForCompiler(a.fset, "gc", nil),
		Error:    func(err error) {}, // collect but don't stop
	}

	pkg, _ := conf.Check(pkgPath, a.fset, astFiles, info)
	// pkg may be nil if there are errors, but info is still partially populated

	ap := &analyzedPkg{
		path:     pkgPath,
		name:     pkgName,
		files:    astFiles,
		info:     info,
		pkg:      pkg,
		srcFiles: goFiles,
	}
	a.packages[pkgPath] = ap
	return nil
}

// SetOverlay sets a virtual file content (for uncommitted edits).
func (a *GoAnalyzer) SetOverlay(file, content string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.overlay[file] = content
}

// ClearOverlay removes a virtual file override.
func (a *GoAnalyzer) ClearOverlay(file string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.overlay, file)
}

// ReindexWithOverlay re-analyzes only the packages affected by current overlays.
func (a *GoAnalyzer) ReindexWithOverlay() error {
	a.mu.Lock()
	defer a.mu.Unlock()

	affected := make(map[string]bool)
	for file := range a.overlay {
		dir := filepath.Dir(file)
		rel, _ := filepath.Rel(a.rootDir, dir)
		affected[rel] = true
	}

	for pkgPath := range affected {
		dir := filepath.Join(a.rootDir, pkgPath)
		if err := a.indexDir(dir); err != nil {
			return err
		}
	}
	return nil
}

// FindSymbol looks up a symbol by name across all packages.
func (a *GoAnalyzer) FindSymbol(name string) []t.Symbol {
	a.mu.RLock()
	defer a.mu.RUnlock()

	var results []t.Symbol
	for _, pkg := range a.packages {
		for ident, obj := range pkg.info.Defs {
			if obj == nil || ident.Name != name {
				continue
			}
			if sym, ok := a.objectToSymbol(obj, pkg); ok {
				results = append(results, sym)
			}
		}
	}
	return results
}

// FindReferences returns all usage sites of a symbol.
func (a *GoAnalyzer) FindReferences(name string, defFile string) []t.Reference {
	a.mu.RLock()
	defer a.mu.RUnlock()

	// First, find the target object
	var target types.Object
	for _, pkg := range a.packages {
		for ident, obj := range pkg.info.Defs {
			if obj == nil || ident.Name != name {
				continue
			}
			pos := a.fset.Position(obj.Pos())
			if defFile == "" || strings.HasSuffix(pos.Filename, defFile) {
				target = obj
				break
			}
		}
		if target != nil {
			break
		}
	}

	if target == nil {
		return nil
	}

	var refs []t.Reference
	for _, pkg := range a.packages {
		for ident, obj := range pkg.info.Uses {
			if obj == target {
				pos := a.fset.Position(ident.Pos())
				refs = append(refs, t.Reference{
					File:   pos.Filename,
					Line:   pos.Line,
					Column: pos.Column,
				})
			}
		}
	}
	return refs
}

// GetCallees returns all functions called by the given function.
// Uses the call graph edge table for O(edges) lookup instead of O(files×symbols)
// AST traversal. Deduplication uses object identity (types.Object pointer).
func (a *GoAnalyzer) GetCallees(funcName string, file string) []t.Symbol {
	a.mu.RLock()
	defer a.mu.RUnlock()

	// Find the target (caller) object — use file suffix to disambiguate
	var target types.Object
	for _, pkg := range a.packages {
		for _, f := range pkg.files {
			ast.Inspect(f, func(n ast.Node) bool {
				fd, ok := n.(*ast.FuncDecl)
				if !ok || fd.Name.Name != funcName {
					return true
				}
				fpos := a.fset.Position(fd.Pos())
				if file != "" && !strings.HasSuffix(fpos.Filename, file) {
					return true
				}
				target = pkg.info.Defs[fd.Name]
				return false
			})
			if target != nil {
				break
			}
		}
		if target != nil {
			break
		}
	}

	if target == nil || a.graph == nil {
		return nil
	}

	// Query the forward edge table
	edges := a.graph.out[target]
	var callees []t.Symbol
	seen := make(map[types.Object]bool)
	for _, edge := range edges {
		if seen[edge.Callee] {
			continue
		}
		seen[edge.Callee] = true
		if sym, ok := a.objectToSymbol(edge.Callee, nil); ok {
			callees = append(callees, sym)
		}
	}
	return callees
}

// GetCallers returns all functions that call the given function.
// defFile optionally disambiguates among same-named symbols across packages
// (suffix match, same pattern as FindReferences).
func (a *GoAnalyzer) GetCallers(funcName string, defFile string) []t.Symbol {
	a.mu.RLock()
	defer a.mu.RUnlock()

	// Find the target object — use defFile suffix to disambiguate when provided
	var target types.Object
	for _, pkg := range a.packages {
		for ident, obj := range pkg.info.Defs {
			if obj == nil || ident.Name != funcName {
				continue
			}
			if _, ok := obj.(*types.Func); !ok {
				continue
			}
			pos := a.fset.Position(obj.Pos())
			if defFile == "" || strings.HasSuffix(pos.Filename, defFile) {
				target = obj
				break
			}
		}
		if target != nil {
			break
		}
	}

	if target == nil || a.graph == nil {
		return nil
	}

	// Query the reverse edge table — O(edges) instead of O(files×symbols)
	edges := a.graph.in[target]
	var callers []t.Symbol
	seen := make(map[types.Object]bool)
	for _, edge := range edges {
		if seen[edge.Caller] {
			continue
		}
		seen[edge.Caller] = true
		if sym, ok := a.objectToSymbol(edge.Caller, nil); ok {
			callers = append(callers, sym)
		}
	}
	return callers
}

// GetImplementors returns all types that implement the given interface.
func (a *GoAnalyzer) GetImplementors(interfaceName string) []t.Symbol {
	a.mu.RLock()
	defer a.mu.RUnlock()

	// Find the interface type
	var ifaceType *types.Interface
	for _, pkg := range a.packages {
		if pkg.pkg == nil {
			continue
		}
		scope := pkg.pkg.Scope()
		obj := scope.Lookup(interfaceName)
		if obj == nil {
			continue
		}
		named, ok := obj.Type().(*types.Named)
		if !ok {
			continue
		}
		iface, ok := named.Underlying().(*types.Interface)
		if !ok {
			continue
		}
		ifaceType = iface
		break
	}

	if ifaceType == nil {
		return nil
	}

	var implementors []t.Symbol
	for _, pkg := range a.packages {
		if pkg.pkg == nil {
			continue
		}
		scope := pkg.pkg.Scope()
		for _, name := range scope.Names() {
			obj := scope.Lookup(name)
			if obj == nil {
				continue
			}
			named, ok := obj.Type().(*types.Named)
			if !ok {
				continue
			}
			// Check if pointer or value receiver implements the interface
			if types.Implements(named, ifaceType) || types.Implements(types.NewPointer(named), ifaceType) {
				if sym, ok := a.objectToSymbol(obj, pkg); ok {
					implementors = append(implementors, sym)
				}
			}
		}
	}
	return implementors
}

// GetDiagnostics runs type checking on all packages and returns errors.
func (a *GoAnalyzer) GetDiagnostics() []t.Diagnostic {
	a.mu.RLock()
	defer a.mu.RUnlock()

	var diags []t.Diagnostic

	for pkgPath, pkg := range a.packages {
		conf := types.Config{
			Importer: importer.ForCompiler(a.fset, "gc", nil),
			Error: func(err error) {
				if te, ok := err.(types.Error); ok {
					pos := a.fset.Position(te.Pos)
					diags = append(diags, t.Diagnostic{
						File:    pos.Filename,
						Line:    pos.Line,
						Column:  pos.Column,
						Message: te.Msg,
						Kind:    "error",
					})
				}
			},
		}
		info := &types.Info{
			Types: make(map[ast.Expr]types.TypeAndValue),
			Defs:  make(map[*ast.Ident]types.Object),
			Uses:  make(map[*ast.Ident]types.Object),
		}
		conf.Check(pkgPath, a.fset, pkg.files, info)
	}
	return diags
}

// ValidateOverlay runs type checking using the current overlay content.
func (a *GoAnalyzer) ValidateOverlay() []t.Diagnostic {
	// Re-parse with overlay and run diagnostics
	savedOverlay := make(map[string]string)
	for k, v := range a.overlay {
		savedOverlay[k] = v
	}

	// Temporarily re-index with overlay
	tmpAnalyzer := NewGoAnalyzer(a.rootDir)
	tmpAnalyzer.overlay = savedOverlay
	_ = tmpAnalyzer.Index()
	return tmpAnalyzer.GetDiagnostics()
}

// ListSymbols returns all symbols in the codebase.
func (a *GoAnalyzer) ListSymbols(filter string) []t.Symbol {
	a.mu.RLock()
	defer a.mu.RUnlock()

	var results []t.Symbol
	for _, pkg := range a.packages {
		for ident, obj := range pkg.info.Defs {
			if obj == nil {
				continue
			}
			if filter != "" && !strings.Contains(strings.ToLower(ident.Name), strings.ToLower(filter)) {
				continue
			}
			if sym, ok := a.objectToSymbol(obj, pkg); ok {
				results = append(results, sym)
			}
		}
	}
	return results
}

// SymbolView returns a 360-degree view of a symbol.
func (a *GoAnalyzer) SymbolView(name string, file string) (*t.SymbolView, error) {
	syms := a.FindSymbol(name)
	if len(syms) == 0 {
		return nil, fmt.Errorf("symbol %q not found", name)
	}

	sym := syms[0]
	if file != "" {
		for _, s := range syms {
			if strings.Contains(s.File, file) {
				sym = s
				break
			}
		}
	}

	view := &t.SymbolView{
		Symbol:     sym,
		Callers:    a.GetCallers(name, file),
		Callees:    a.GetCallees(name, file),
		References: a.FindReferences(name, file),
	}

	// If it's an interface, find implementors
	if sym.Kind == t.KindInterface {
		for _, impl := range a.GetImplementors(name) {
			view.ImplementedBy = append(view.ImplementedBy, impl.Package+"."+impl.Name)
		}
	}

	return view, nil
}

// Impact, ImpactAnalysis, findTargetObject, Trace and the AST helper layer
// moved to analyzer_impact.go (file size ratchet).

// SearchCode performs a text search across all indexed Go files.
func (a *GoAnalyzer) SearchCode(query string, caseSensitive bool) []t.Reference {
	a.mu.RLock()
	defer a.mu.RUnlock()

	var matches []t.Reference
	q := query
	if !caseSensitive {
		q = strings.ToLower(query)
	}

	for _, pkg := range a.packages {
		for _, file := range pkg.srcFiles {
			content, err := os.ReadFile(file)
			if err != nil {
				continue
			}

			lines := strings.Split(string(content), "\n")
			for i, line := range lines {
				text := line
				if !caseSensitive {
					text = strings.ToLower(line)
				}

				if strings.Contains(text, q) {
					matches = append(matches, t.Reference{
						File: file,
						Line: i + 1,
					})
				}
			}
		}
	}
	return matches
}
