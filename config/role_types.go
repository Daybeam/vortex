package config

import "encoding/json"

// Role and RoleGroup declarations: who does the work, what it may reach, and
// how a group of roles is orchestrated.
//
// Split out of types.go (file size ratchet). Role is the largest struct in the
// config package and carries a lot of design commentary (CoreTools,
// MinimalPrompt); keeping it beside the group types means the "who runs the
// step" surface reads in one place, separate from providers and system tuning.

type RoleFallback struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

type Role struct {
	ID                  string       `json:"id"`
	Domain              string       `json:"domain,omitempty"` // optional domain tag for experience partitioning, observability grouping, UI display (see VERTICAL_DOMAIN_PLUGIN_ARCHITECTURE.md)
	Version             string       `json:"version,omitempty"`
	Author              string       `json:"author,omitempty"`
	MutableByAgent      bool         `json:"mutable_by_agent,omitempty"`
	Name                string       `json:"name"`
	BaseCapability      string       `json:"base_capability"`
	BoundSkills         []string     `json:"bound_skills"`
	BoundMCPBindings    []MCPBinding `json:"bound_mcp_bindings"`
	Requires            []string     `json:"requires,omitempty"`
	Optional            []string     `json:"optional,omitempty"`
	Generatable         bool         `json:"generatable,omitempty"`
	AllowDynamicSkills  bool         `json:"allow_dynamic_skills"`
	AllowDynamicMCPs    bool         `json:"allow_dynamic_mcps"`
	MaxAdditionalSkills int          `json:"max_additional_skills"`
	CallableTiers       []string     `json:"callable_tiers,omitempty"` // tiers that may name this role; empty = any (see CallableByAdmin)
	// CoreTools narrows the built-in _core tool surface for this role:
	//   absent (nil)   -> every core tool (the DEFAULT — core tools are part
	//                     of the engine's operating mechanism: step hand-offs
	//                     flow through the shared output directory via
	//                     write_file/read_file; A6 flip to "absent = none"
	//                     was reverted by product decision 2026-10-22)
	//   []             -> none (task_planner's case)
	//   ["read_file"]  -> only the named ones
	//   ["*"]          -> every core tool (explicit, self-documenting form)
	//
	// Added 2026-10-19 for the task_planner. Every spawn gets the _core server
	// attached by default (spawner_mcp.go buildMCPServers), which hands a planner
	// write_file and execute_code — so a planner that decides to "just do the
	// task" already can, and its instruction claiming "you have no tools" is
	// simply false. Hiding a tool from the advertised schema is not enough
	// either: spawner_tool_exec.go dispatches on CoreToolNames alone, with no
	// role check, so a named call would still run. This field is therefore
	// enforced at BOTH ends — schema assembly and dispatch.
	CoreTools []string `json:"core_tools,omitempty"`
	// MinimalPrompt opts the role out of the framework's own framing. When
	// true, the prompt assembler omits two fragments it otherwise appends to
	// every role:
	//
	//   (a) "## Core File & Code Tools" — the claim that write_file, read_file
	//       and execute_code are available. For a role with core_tools: [] that
	//       claim is false, and a model told it can write files will try to.
	//   (b) the SubagentOutput contract (status/confidence/result/attachments)
	//       plus its "you may use <thought> blocks before the JSON" allowance.
	//       A role that defines its own output shape in its instruction — the
	//       task planner emitting a bare {"steps": [...]} — is pulled in two
	//       directions by the generic contract, and the <thought> allowance
	//       silently spends the response budget before the real answer starts.
	//
	// Measured 2026-10-19 (gemini-3-flash, AppWorld 4fab96f_3): the planner
	// wrote a long <thought> preamble, then began the plan, and the answer was
	// cut off mid-tool-name; thought-stripping left a 572-byte fragment that
	// failed as "unknown tool name venmo__".
	MinimalPrompt   bool              `json:"minimal_prompt,omitempty"`
	Provider        string            `json:"provider,omitempty"`
	Model           string            `json:"model,omitempty"`
	Fallbacks       []RoleFallback    `json:"fallbacks,omitempty"`
	DisableFallback bool              `json:"disable_fallback,omitempty"`
	Instruction     string            `json:"instruction,omitempty"`
	Rules           string            `json:"rules,omitempty"`
	Extends         string            `json:"extends,omitempty"`
	Purpose         string            `json:"purpose,omitempty"`
	BestFor         string            `json:"best_for,omitempty"`
	Examples        []string          `json:"examples,omitempty"`
	Metadata        map[string]string `json:"metadata,omitempty"`

	// ContextPolicy is the role-level default for how upstream context flows
	// into this role's prompt. Step-level ContextPolicy takes precedence.
	// "standard" (default): upstream results flow in full.
	// "labeled": engine injects a source-label header before upstream content.
	// "isolated": no upstream text; only declarative refs received.
	// See docs/completed/2026-12-02/CHARTER_INJECTION_AND_CONTESTED_ADJUDICATION.md §三.
	ContextPolicy string `json:"context_policy,omitempty"`
}

// ─── RoleGroup Types ─────────────────────────────────────────────────────

type GroupPolicy string

const (
	GroupPolicySequential     GroupPolicy = "sequential"
	GroupPolicyParallel       GroupPolicy = "parallel"
	GroupPolicyVoting         GroupPolicy = "voting"
	GroupPolicyChainOfThought GroupPolicy = "chain_of_thought"
	GroupPolicySOP            GroupPolicy = "sop"
)

type GroupMember struct {
	RoleID           string  `json:"role_id"`
	TaskTemplate     string  `json:"task_template,omitempty"`
	ProviderOverride string  `json:"provider,omitempty"`
	Weight           float64 `json:"weight,omitempty"`
	Optional         bool    `json:"optional,omitempty"`
}

// UnmarshalJSON implements custom unmarshaling for GroupMember to support
// "role" as an alias for "role_id", mirroring Role.UnmarshalJSON above.
func (m *GroupMember) UnmarshalJSON(data []byte) error {
	type Alias GroupMember
	aux := &struct {
		Role string `json:"role"`
		*Alias
	}{
		Alias: (*Alias)(m),
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	if m.RoleID == "" && aux.Role != "" {
		m.RoleID = aux.Role
	}
	return nil
}

type RoleGroup struct {
	ID               string            `json:"id"`
	Name             string            `json:"name"`
	Description      string            `json:"description"`
	Members          []GroupMember     `json:"members"`
	Policy           GroupPolicy       `json:"policy"`
	SOPRef           string            `json:"sop_ref,omitempty"`
	AggregatorRoleID string            `json:"aggregator_role_id,omitempty"`
	MaxParallelism   int               `json:"max_parallelism,omitempty"`
	Domain           string            `json:"domain,omitempty"`
	Purpose          string            `json:"purpose,omitempty"`
	BestFor          string            `json:"best_for,omitempty"`
	Examples         []string          `json:"examples,omitempty"`
	Metadata         map[string]string `json:"metadata,omitempty"`
}
