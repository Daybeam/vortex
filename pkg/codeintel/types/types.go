package types

// SymbolKind represents the kind of a code symbol
type SymbolKind string

const (
	KindFunction  SymbolKind = "function"
	KindMethod    SymbolKind = "method"
	KindInterface SymbolKind = "interface"
	KindStruct    SymbolKind = "struct"
	KindType      SymbolKind = "type"
	KindVar       SymbolKind = "var"
	KindConst     SymbolKind = "const"
	KindField     SymbolKind = "field"
)

// Position is a location in a source file
type Position struct {
	File   string `json:"file"`
	Line   int    `json:"line"`
	Column int    `json:"column"`
}

// Symbol represents a named code entity
type Symbol struct {
	Name       string     `json:"name"`
	Kind       SymbolKind `json:"kind"`
	Package    string     `json:"package"`
	File       string     `json:"file"`
	Line       int        `json:"line"`
	Signature  string     `json:"signature"`
	DocComment string     `json:"doc_comment,omitempty"`
	Exported   bool       `json:"exported"`
	Receiver   string     `json:"receiver,omitempty"`
}

// CallEdge represents a call relationship
type CallEdge struct {
	CallerFile string `json:"caller_file"`
	CallerName string `json:"caller_name"`
	CalleeName string `json:"callee_name"`
	CallLine   int    `json:"call_line"`
}

// ImplementsEdge represents an interface implementation relationship
type ImplementsEdge struct {
	TypeName      string `json:"type_name"`
	TypeFile      string `json:"type_file"`
	InterfaceName string `json:"interface_name"`
	InterfaceFile string `json:"interface_file"`
}

// Reference is a usage location of a symbol
type Reference struct {
	File   string `json:"file"`
	Line   int    `json:"line"`
	Column int    `json:"column"`
}

// Diagnostic is a type error or warning
type Diagnostic struct {
	File    string `json:"file"`
	Line    int    `json:"line"`
	Column  int    `json:"column"`
	Message string `json:"message"`
	Kind    string `json:"kind"` // "error" | "warning"
}

// ImpactResult holds the blast radius of changing a symbol
type ImpactResult struct {
	TargetSymbol    string   `json:"target_symbol"`
	DirectCallers   []Symbol `json:"direct_callers"`
	IndirectCallers []Symbol `json:"indirect_callers"`
	Implementors    []Symbol `json:"implementors,omitempty"`
	AffectedFiles   []string `json:"affected_files"`
	RiskLevel       string   `json:"risk_level"` // low/medium/high/critical

	// S3 additions — budget-aware BFS results
	Truncated       bool     `json:"truncated,omitempty"`        // hit MaxDepth or MaxNodes
	Direction       string   `json:"direction,omitempty"`        // upstream|downstream|both
	DepthReached    int      `json:"depth_reached,omitempty"`    // max depth actually reached
	RiskBasis       string   `json:"risk_basis,omitempty"`       // human-readable severity breakdown
	UnresolvedCalls int      `json:"unresolved_calls,omitempty"` // function values, closures, etc.
	AmbiguousEdges  []string `json:"ambiguous_edges,omitempty"`  // interface dispatch paths
}

// Budget controls BFS traversal limits for impact analysis.
type Budget struct {
	MaxDepth      int  `json:"max_depth"`       // default 6
	MaxNodes      int  `json:"max_nodes"`       // default 200
	IncludeTests  bool `json:"include_tests"`   // default false
}

// ImpactQuery specifies parameters for impact analysis.
type ImpactQuery struct {
	Symbol    string  `json:"symbol"`
	File      string  `json:"file,omitempty"`      // disambiguate same-named symbols
	Direction string  `json:"direction,omitempty"` // upstream|downstream|both (default upstream)
	Budget    Budget  `json:"budget,omitempty"`
}

// TraceQuery specifies parameters for call-path tracing between two symbols.
type TraceQuery struct {
	From     string `json:"from"`
	To       string `json:"to"`
	FromFile string `json:"from_file,omitempty"` // disambiguate same-named symbols
	ToFile   string `json:"to_file,omitempty"`   // disambiguate same-named symbols
	MaxDepth int    `json:"max_depth,omitempty"` // default 6
}

// TraceStep is one node in a call path.
type TraceStep struct {
	Symbol string `json:"symbol"`
	File   string `json:"file"`
	Kind   string `json:"kind"` // start | call | method_call | interface_dispatch
}

// TraceResult holds the result of a trace query.
// Three states: Found=true (path exists), Found=false+Truncated=false (no path),
// Found=false+Truncated=true (search exceeded MaxDepth, path may exist).
type TraceResult struct {
	From      string      `json:"from"`
	To        string      `json:"to"`
	Found     bool        `json:"found"`
	Truncated bool        `json:"truncated,omitempty"`
	Path      []TraceStep `json:"path,omitempty"`
	Ambiguous bool        `json:"ambiguous,omitempty"` // path contains interface_dispatch edge
}

// SessionStatus tracks the state of an edit session
type SessionStatus string

const (
	SessionOpen       SessionStatus = "open"
	SessionValidated  SessionStatus = "validated"
	SessionCommitting SessionStatus = "committing" // crash-recovery sentinel
	SessionCommitted  SessionStatus = "committed"
	SessionRolledBack SessionStatus = "rolled_back"
	SessionConflict   SessionStatus = "conflict"
)

// FileEntry tracks per-file state within a session snapshot
type FileEntry struct {
	// SnapshotPath is the path of the saved original inside the snapshot dir
	SnapshotPath string `json:"snapshot_path"`
	// TargetPath is the real on-disk destination
	TargetPath string `json:"target_path"`
	// TmpPath is the .tmp_ci file written before rename
	TmpPath string `json:"tmp_path"`
	// Renamed is true after os.Rename succeeded for this file
	Renamed bool `json:"renamed"`
	// OriginalHash is the SHA-256 of the original content (for conflict detection)
	OriginalHash string `json:"original_hash"`
}

// Manifest is written to disk before commit begins (crash-recovery journal)
type Manifest struct {
	SessionID string        `json:"session_id"`
	Phase     SessionStatus `json:"phase"`
	Files     []FileEntry   `json:"files"`
}

// EditSession tracks a group of atomic edits (in-memory state)
type EditSession struct {
	ID       string            `json:"id"`
	Status   SessionStatus     `json:"status"`
	Edits    map[string]string `json:"edits"`    // file -> new content
	Original map[string]string `json:"original"` // file -> original content
	Errors   []Diagnostic      `json:"errors,omitempty"`
	// SnapshotDir is the directory holding the manifest + original file copies
	SnapshotDir string `json:"snapshot_dir,omitempty"`
}

// SymbolView is a 360-degree view of a symbol
type SymbolView struct {
	Symbol        Symbol      `json:"symbol"`
	Callers       []Symbol    `json:"callers"`
	Callees       []Symbol    `json:"callees"`
	Implements    []string    `json:"implements,omitempty"`
	ImplementedBy []string    `json:"implemented_by,omitempty"`
	References    []Reference `json:"references"`
}

// ConflictError is returned when a concurrent modification is detected
type ConflictError struct {
	File         string `json:"file"`
	ExpectedHash string `json:"expected_hash"`
	ActualHash   string `json:"actual_hash"`
}

func (e *ConflictError) Error() string {
	return "conflict on " + e.File + ": file was modified externally since session began"
}
