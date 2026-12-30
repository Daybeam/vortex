package schemas

// ToolCall represents a single tool call from a provider.
type ToolCall struct {
	Name      string         `json:"name"`
	Arguments map[string]any `json:"arguments"`
	CallID    string         `json:"call_id"`
	// ArgumentsRaw holds the model's original JSON text when it could not be
	// parsed. Arguments is nil in that case, and nil is indistinguishable from
	// "the model sent no arguments" — which every dispatch path turns into an
	// empty map, so a tool then fails with a misleading "missing argument x"
	// instead of "your JSON was broken at byte N". Keeping the text lets the
	// engine say the true thing and lets the model repair its own output.
	// Never populated on the happy path.
	ArgumentsRaw string `json:"arguments_raw,omitempty"`
	// ArgumentsBroken marks a call whose Arguments could not be parsed. The
	// engine refuses to execute it; the model gets a tool error carrying
	// ArgumentsRaw (truncated) so it can re-emit valid JSON.
	ArgumentsBroken bool `json:"arguments_broken,omitempty"`
}

// SecretProvider is the interface for resolving API keys and other secrets.
type SecretProvider interface {
	GetSecret(key string) (string, error)
}

// CompleteRequest defines the parameters for a completion request.
// The Block-based fields split content into Protected (zero-compression,
// verbatim — e.g. SOP rules, system prompt, artifact contracts) and
// Volatile (compressible — e.g. tool outputs, raw logs, upstream history).
// This is the architectural fix for the "Compaction Cliff" (arXiv:2608.22752):
// without it, Audit+Squeeze apply dedup/pruning uniformly to System and
// User, quietly eroding the rules layer when long task logs push the
// context window past its budget.
type CompleteRequest struct {
	System string
	User   string

	// Legacy block form (Volatile only). Still supported for backward compat.
	SystemBlocks []ContentBlock
	UserBlocks   []ContentBlock

	// Protected Zones (Anti-Cliff, ADDED 2026-08-27). These blocks are NEVER
	// compressed by ContextManager.Squeeze at any level (Light/Aggressive/
	// Critical); they survive verbatim. Only Volatile content is compressed.
	ProtectedSystemBlocks []ContentBlock
	ProtectedUserBlocks   []ContentBlock
	VolatileSystemBlocks  []ContentBlock
	VolatileUserBlocks    []ContentBlock

	Model            string
	MaxTokens        int
	Temperature      *float32
	FrequencyPenalty *float32
	MCPServers       []MCPServerDef
	Attachments      []Attachment
	Secrets          SecretProvider
	ForceToolCall    bool
	Constraints      map[string]any // Field Name -> Value (e.g., "grammar" -> "...")
	CompressionHint  string
}

// ContentBlock represents a segment of content with optional caching instructions.
type ContentBlock struct {
	Type         string         `json:"type"` // "text", "image" (future)
	Text         string         `json:"text,omitempty"`
	CacheControl string         `json:"cache_control,omitempty"` // e.g. "ephemeral" for Anthropic
	Category     string         `json:"category,omitempty"`      // semantic category for token-proportion observability (e.g. "skills", "constraints")
	Metadata     map[string]any `json:"metadata,omitempty"`
}

// ToolAnnotations mirrors the MCP standard tool annotations (MCP spec
// 2026-07-28). These are hints from the server, treated as untrusted input
// by the host — the host policy can only be stricter, never more permissive.
type ToolAnnotations struct {
	Title           string `json:"title,omitempty"`
	ReadOnlyHint    bool   `json:"readOnlyHint,omitempty"`
	DestructiveHint bool   `json:"destructiveHint,omitempty"`
	IdempotentHint  bool   `json:"idempotentHint,omitempty"`
	OpenWorldHint   bool   `json:"openWorldHint,omitempty"`
}

// ConfirmationDescriptor carries the MCP server's confirmation declaration
// (via _meta.io.orchestrator/confirmation). The host renders a confirmation
// card from this descriptor + the real call arguments — never from MCP-provided
// free text. See docs/plan/mcp-confirmation-ui-design.md §3 L0.
type ConfirmationDescriptor struct {
	Version              int                  `json:"version"`
	Template             string               `json:"template"`              // host template enum
	Risk                 string               `json:"risk"`                  // critical|high|medium|low
	RequiresConfirmation string               `json:"requires_confirmation"` // always|unless_policy|never
	Subject              *ConfirmationSubject `json:"subject,omitempty"`
	Effects              []ConfirmationEffect `json:"effects,omitempty"`
	Reversible           bool                 `json:"reversible,omitempty"`
	Preview              *ConfirmationPreview `json:"preview,omitempty"`
	I18n                 map[string]any       `json:"i18n,omitempty"`
	Policy               *ConfirmationPolicy  `json:"policy,omitempty"`
}

// ConfirmationEffect describes one effect of a confirmed operation.
type ConfirmationEffect struct {
	Kind      string `json:"kind"`                 // delete|create|modify|send|grant
	Target    string `json:"target"`               // JSONPath into $.arguments
	CountFrom string `json:"count_from,omitempty"` // JSONPath into $.preview
}

// ConfirmationSubject identifies the target resource of the operation,
// rendered from real call arguments via JSONPath.
type ConfirmationSubject struct {
	Label string `json:"label"`
	From  string `json:"from"` // JSONPath into $.arguments
}

// ConfirmationPreview specifies how to generate a before/after preview.
type ConfirmationPreview struct {
	Tool     string `json:"tool"`                // preview tool name
	ArgsFrom string `json:"args_from,omitempty"` // JSONPath into $.arguments
}

// ConfirmationPolicy controls host-side confirmation behavior.
type ConfirmationPolicy struct {
	AllowRemember bool `json:"allow_remember,omitempty"`
	TTLSeconds    int  `json:"ttl_seconds,omitempty"`
}

// ── P2: Protocol alignment types (MCP 2026-07-28) ─────────────────────────

// ClientCapabilities declares what the Orchestrator host supports to the MCP
// server during initialize. Sent in the initialize request's _meta field.
// See docs/plan/mcp-confirmation-ui-design.md §4.4.
type ClientCapabilities struct {
	Elicitation *ElicitationCapability    `json:"elicitation,omitempty"`
	Extensions  map[string]map[string]any `json:"extensions,omitempty"`
}

// ElicitationCapability declares support for elicitation form/url modes.
type ElicitationCapability struct {
	Form map[string]any `json:"form,omitempty"`
	URL  map[string]any `json:"url,omitempty"`
}

// HostApprovalCapability is the Orchestrator's custom capability that tells
// MCP servers the host provides blocking human approval before side effects,
// with signed nonce-bound receipts. This addresses the protocol gap identified
// in arXiv:2611.02527v1 (§2, finding #7): servers can't see whether the host
// has obtained human approval, so they either fail-open or redundantly prompt.
// By declaring this capability, the Orchestrator tells servers: "I gate
// destructive operations with human approval; you can rely on it."
type HostApprovalCapability struct {
	Version    int    `json:"version"`
	Guarantees string `json:"guarantees"`
	Receipt    string `json:"receipt"`
}

// HostApprovalMeta is the _meta payload sent with each tools/call request to
// remind the server that the host provides approval gating.
type HostApprovalMeta struct {
	HostApproval *HostApprovalCapability `json:"io.orchestrator/host-approval,omitempty"`
}

// ElicitationRequest represents an elicitation/create request embedded in a
// tool call result (MCP 2026-07-28 InputRequiredResult). The server returns
// this when it needs user input before proceeding. The host normalizes it into
// a ConfirmationContext and raises a DecisionHumanApprovalRequired.
type ElicitationRequest struct {
	RequestedSchema map[string]any `json:"requestedSchema,omitempty"`
	Message         string         `json:"message,omitempty"`
}

// InputRequiredResult is the MCP 2026-07-28 result type returned by tools/call
// when the server needs user input. The host detects this in the tool call
// response and normalizes it into the same confirmation flow as L0 declarative
// confirmations. See docs/plan/mcp-confirmation-ui-design.md §3 L1.
type InputRequiredResult struct {
	Content []map[string]any   `json:"content,omitempty"`
	Meta    *InputRequiredMeta `json:"_meta,omitempty"`
}

// InputRequiredMeta carries the elicitation request in the _meta field of an
// InputRequiredResult.
type InputRequiredMeta struct {
	Elicitation *ElicitationRequest `json:"io.modelcontextprotocol/elicitation,omitempty"`
}

// ToolDefinition represents a single tool's schema.
type ToolDefinition struct {
	Name         string         `json:"name"`
	Description  string         `json:"description"`
	InputSchema  map[string]any `json:"input_schema"`
	OutputSchema map[string]any `json:"output_schema,omitempty"`

	// MCP standard annotations (spec 2026-07-28). Parsed from tools/list
	// "annotations" field. Nil when the server provides none — the host
	// treats unannotated tools as potentially destructive (fail-closed).
	Annotations *ToolAnnotations `json:"annotations,omitempty"`

	// Orchestrator confirmation descriptor (parsed from tools/list _meta
	// "io.orchestrator/confirmation"). Drives the host-side confirmation
	// card when the tool requires human approval before execution.
	Confirmation *ConfirmationDescriptor `json:"confirmation,omitempty"`

	// Raw tools/list _meta object, passed through for host-side consumers
	// (interaction slot / catalog / control metadata). Providers never send
	// this to the model: they map only name, description and input_schema.
	Meta map[string]any `json:"_meta,omitempty"`

	// LlamaHub-inspired metadata for standardized SAV loops
	VerificationMethod []string `json:"verification_method,omitempty"` // e.g. ["read_file", "ls"]
	RiskLevel          string   `json:"risk_level,omitempty"`          // e.g. "low", "medium", "high"
}

// MCPServerDef defines an MCP server to be used by the provider.
type MCPServerDef struct {
	Name         string           `json:"name"`
	URL          string           `json:"url"`
	AllowedTools []string         `json:"allowed_tools,omitempty"`
	Tools        []ToolDefinition `json:"tools,omitempty"` // Full schemas for the model
}

// ProviderResponse is the structured response from an AI provider.
type ProviderResponse struct {
	Text             string     `json:"text"`
	ToolCalls        []ToolCall `json:"tool_calls,omitempty"`
	StopReason       string     `json:"stop_reason"`
	PromptTokens     int        `json:"prompt_tokens"`
	CompletionTokens int        `json:"completion_tokens"`
	CacheWriteTokens int        `json:"cache_write_tokens,omitempty"`
	CacheReadTokens  int        `json:"cache_read_tokens,omitempty"`
}
