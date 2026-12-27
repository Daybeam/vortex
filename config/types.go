package config

import (
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/daybeam/vortex/pkg/filters"
	"github.com/daybeam/vortex/schemas"
)

// envAPIKeyCache caches os.Getenv results for API key env vars.
// audit PERF-HIGH-2 (2026-10-08): eliminates per-LLM-request syscall.
var envAPIKeyCache sync.Map

// InvalidateAllEnvAPIKeys clears all cached env API keys. Called after a
// config reload (loadLocked) so ResolveAPIKey re-reads os.Getenv, picking
// up .env changes when StartWatcher triggers a reload.
// See docs/completed/2026-10-17/ENV_MIGRATION_HOT_RELOAD_DESIGN.md §change 4.
func InvalidateAllEnvAPIKeys() {
	envAPIKeyCache.Range(func(key, _ any) bool {
		envAPIKeyCache.Delete(key)
		return true
	})
}

func (p *ProviderConfig) ResolveAPIKey(sp schemas.SecretProvider) string {
	if p.APIKey != "" {
		return p.APIKey
	}
	if p.APIKeyEnv != "" {
		if sp != nil {
			val, _ := sp.GetSecret(p.APIKeyEnv)
			return val
		}
		// audit PERF-HIGH-2: cache os.Getenv — called on every LLM request.
		if v, ok := envAPIKeyCache.Load(p.APIKeyEnv); ok {
			return v.(string)
		}
		val := os.Getenv(p.APIKeyEnv)
		envAPIKeyCache.Store(p.APIKeyEnv, val)
		return val
	}
	return ""
}

func (p *ProviderConfig) HasCapability(cap string) bool {
	for _, c := range p.Capabilities {
		if c == cap {
			return true
		}
	}
	return false
}

func (p *ProviderConfig) SupportsVisionHeuristic() bool {
	if p.HasCapability(CapVision) {
		return true
	}
	if p.SupportsVision != nil {
		return *p.SupportsVision
	}
	m := strings.ToLower(p.Model)
	if strings.HasPrefix(m, "claude-3") {
		return true
	}
	if strings.Contains(m, "gpt-4o") || strings.Contains(m, "vision") {
		return true
	}
	if strings.Contains(m, "gemini") {
		return true
	}
	if strings.Contains(m, "llama-3.2") && strings.Contains(m, "vision") {
		return true
	}
	return false
}

type ModelArchetype string

const (
	ArchetypeAR        ModelArchetype = "ar"
	ArchetypeDiffusion ModelArchetype = "diffusion"
)

const (
	CapVision = "vision"
	CapT2I    = "t2i"
	CapT2V    = "t2v"
	CapCoding = "coding"
	CapTools  = "tools"
)

// VisionCompressionConfig controls server-side image compression for VLM
// attachments. See docs/completed/2026-12-02/HYBRID_VLM_STRATEGY_DESIGN.md §3, §5.
type VisionCompressionConfig struct {
	MaxEdge     int `json:"max_edge,omitempty"`     // default 1568
	MinEdge     int `json:"min_edge,omitempty"`     // default 512
	JPEGQuality int `json:"jpeg_quality,omitempty"` // default 85
}

// VisionFallbackConfig controls VLM captioning fallback when the primary
// model does not support vision. See docs/completed/2026-12-02/HYBRID_VLM_STRATEGY_DESIGN.md §4.2, §5.
type VisionFallbackConfig struct {
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
	Enabled  bool   `json:"enabled,omitempty"`
}

// DefaultVisionCompression returns the default compression config with
// sensible values when config fields are zero.
func DefaultVisionCompression() VisionCompressionConfig {
	return VisionCompressionConfig{
		MaxEdge:     1568,
		MinEdge:     512,
		JPEGQuality: 85,
	}
}

type SourceType string

const (
	SourceInternalStatic  SourceType = "internal_static"
	SourceExternalDynamic SourceType = "external_dynamic"
)

const (
	DomainGeneral   = "general"
	DomainCoding    = "coding"
	DomainResearch  = "research"
	DomainDevOps    = "devops"
	DomainFinancial = "financial"
	DomainMedia     = "media"
)

type ProviderConfig struct {
	Provider               string             `json:"provider"`
	Protocol               string             `json:"protocol,omitempty"`
	Model                  string             `json:"model"`
	Family                 string             `json:"family,omitempty"`
	EmbeddingModel         string             `json:"embedding_model,omitempty"`
	Archetype              ModelArchetype     `json:"archetype,omitempty"`
	APIKey                 string             `json:"api_key,omitempty"`
	APIKeyEnv              string             `json:"api_key_env,omitempty"`
	APIKeys                []string           `json:"api_keys,omitempty"`
	BaseURL                string             `json:"base_url,omitempty"`
	Temperature            *float32           `json:"temperature,omitempty"`
	FrequencyPenalty       *float32           `json:"frequency_penalty,omitempty"`
	MaxContextWindow       int                `json:"max_context_window,omitempty"`
	EffectiveContextWindow int                `json:"effective_context_window,omitempty"`
	TokenLimit             int                `json:"token_limit,omitempty"`
	ReserveTokens          int                `json:"reserve_tokens,omitempty"`
	RateLimit              *RateLimit         `json:"rate_limit,omitempty"`
	Extra                  map[string]any     `json:"extra,omitempty"`
	Capabilities           []string           `json:"capabilities,omitempty"`
	SupportsVision         *bool              `json:"supports_vision,omitempty"`
	Instances              []ProviderInstance `json:"instances,omitempty"`
	PoolID                 string             `json:"pool_id,omitempty"`
	ValidFrom              *time.Time         `json:"valid_from,omitempty"`
	ValidUntil             *time.Time         `json:"valid_until,omitempty"`
	// FallbackChain is an ordered list of provider configs to try as fallbacks
	// when the primary provider fails. Each is created via the factory and
	// wrapped with its own retry/rate-limit. The FallbackProvider tries
	// providers sequentially: primary → fallback1 → fallback2 → ...
	// This is complementary to the ProviderRouter (which does automatic
	// pool-based round-robin + health detection). Use FallbackChain for
	// explicit ordered failover (e.g., cloud → local → dummy).
	FallbackChain []ProviderConfig `json:"fallback_chain,omitempty"`
}

type ProviderInstance struct {
	ID         string     `json:"id"`
	APIKey     string     `json:"api_key,omitempty"`
	APIKeyEnv  string     `json:"api_key_env,omitempty"`
	BaseURL    string     `json:"base_url,omitempty"`
	ValidFrom  *time.Time `json:"valid_from,omitempty"`
	ValidUntil *time.Time `json:"valid_until,omitempty"`
}

// IsWithinValidity reports whether the provider config's key is within its
// configured validity window. nil timestamps mean unbounded on that side.
func (p *ProviderConfig) IsWithinValidity(now time.Time) bool {
	if p.ValidFrom != nil && now.Before(*p.ValidFrom) {
		return false
	}
	if p.ValidUntil != nil && now.After(*p.ValidUntil) {
		return false
	}
	return true
}

// IsWithinValidity reports whether the instance's key is within its configured
// validity window. Falls back to the parent ProviderConfig's window if the
// instance has no own validity settings.
func (p *ProviderInstance) IsWithinValidity(now time.Time, parent *ProviderConfig) bool {
	if p.ValidFrom != nil && now.Before(*p.ValidFrom) {
		return false
	}
	if p.ValidUntil != nil && now.After(*p.ValidUntil) {
		return false
	}
	if p.ValidFrom == nil && p.ValidUntil == nil && parent != nil {
		return parent.IsWithinValidity(now)
	}
	return true
}

type RateLimit struct {
	RequestsPerMinute int   `json:"requests_per_minute"`
	RetryWaitSeconds  []int `json:"retry_wait_seconds"`
}

func (s *Skill) InitFilter() {
	keywords := strings.FieldsFunc(
		strings.ToLower(fmt.Sprintf("%s %s %s %s", s.Name, s.Capability, s.Domain, s.Description)),
		func(r rune) bool {
			return r == ' ' || r == ',' || r == '.' || r == '!' || r == '?' || r == ';' || r == ':' || r == '(' || r == ')' || r == '[' || r == ']'
		},
	)
	s.Filter = filters.NewCuckooToolFilter(uint(len(keywords)))
	for _, k := range keywords {
		if len(k) >= 3 {
			s.Filter.Add(k)
		}
	}
}

func (s *Skill) GetPrompt(modelID string, familyOverride ...string) (string, error) {
	family := ""
	if len(familyOverride) > 0 && familyOverride[0] != "" {
		family = familyOverride[0]
	} else {
		family = detectFamily(modelID)
	}
	if impl, ok := s.Implementations[family]; ok {
		return impl.SystemPrompt, nil
	}
	if impl, ok := s.Implementations["default"]; ok {
		return impl.SystemPrompt, nil
	}
	return "", fmt.Errorf("skill %q has no implementation for family %q and no default fallback", s.ID, family)
}

// ExecutionMode, SkillImplementation, Skill and SkillManifest moved to
// skill_types.go (file size ratchet).

func (m *MCPDef) ResolveForPlatform() (command string, args []string, dir string, env map[string]string) {
	command, args, dir, env = m.Command, m.Args, m.Dir, m.Env
	if m.PlatformOverrides == nil {
		return
	}
	ov, ok := m.PlatformOverrides[runtime.GOOS]
	if !ok {
		return
	}
	if ov.Command != "" {
		command = ov.Command
	}
	if len(ov.Args) > 0 {
		args = ov.Args
	}
	if ov.Dir != "" {
		dir = ov.Dir
	}
	if len(ov.Env) > 0 {
		env = ov.Env
	}
	return
}

func (m *MCPDef) InitFilter() {
	expected := uint(len(m.AvailableTools))
	if expected == 0 {
		expected = 100
	}
	if m.Command != "" {
		m.ToolFilter = filters.NewBloomToolFilter(expected)
	} else {
		m.ToolFilter = filters.NewCuckooToolFilter(expected)
	}
	for _, t := range m.AvailableTools {
		m.ToolFilter.Add(t)
	}
}

const (
	DiscoveryPending = "pending"
	DiscoveryOK      = "ok"
	DiscoveryFailed  = "failed"
	DiscoveryNoAuth  = "no_auth"
	DiscoveryNoURL   = "no_url"
)

// MCPDef + FewShotExample moved to mcp_def.go (file size ratchet).

// ── Unified Capability Driver Pattern ──────────────────────────────────────
//
// Implements docs/completed/2026-09-15/UNIFIED_CAPABILITY_DISCOVERY_DESIGN.md.
// Decouples capability discovery from execution: whether a capability is a
// remote SSE endpoint or (future) a local binary, the orchestrator interacts
// with it through the same CapabilityDriver lifecycle.

// CapabilityTransport declares how a capability is reached.
type CapabilityTransport string

const (
	TransportRemoteSSE    CapabilityTransport = "remote_sse"    // Phase 1: remote SSE/HTTP MCP
	TransportLocalProcess CapabilityTransport = "local_process" // Phase 2 (future): local binary
	TransportSandboxJIT   CapabilityTransport = "sandbox_jit"   // Phase 2 (future): sandboxed script
)

// CapabilityDef is the transport-agnostic declaration of one external capability.
// For TransportRemoteSSE, Endpoint is the SSE URL. For future transports,
// Endpoint is the local binary path or script reference.
type CapabilityDef struct {
	ID        string              `json:"id"`
	Transport CapabilityTransport `json:"transport"`
	Endpoint  string              `json:"endpoint"`
	Manifest  map[string]any      `json:"manifest,omitempty"`
}

func (r *Role) UnmarshalJSON(data []byte) error {
	type Alias Role
	aux := &struct {
		RoleID string `json:"role_id"`
		Role   string `json:"role"`
		*Alias
	}{
		Alias: (*Alias)(r),
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	if r.ID == "" {
		if aux.RoleID != "" {
			r.ID = aux.RoleID
		} else if aux.Role != "" {
			r.ID = aux.Role
		}
	}
	return nil
}

func (r *Role) BoundMCPIDs() []string {
	ids := make([]string, len(r.BoundMCPBindings))
	for i, b := range r.BoundMCPBindings {
		ids[i] = b.MCPID
	}
	return ids
}

func (r *Role) GetBinding(mcpID string) *MCPBinding {
	for i := range r.BoundMCPBindings {
		if r.BoundMCPBindings[i].MCPID == mcpID {
			return &r.BoundMCPBindings[i]
		}
	}
	return nil
}

type MCPBinding struct {
	MCPID string `json:"mcp_id"`
	// AllowedTools restricts which tools from the bound MCP are exposed.
	// Empty (nil/zero-length) means ALL tools are exposed — no restriction.
	// This is by design: if you don't want any tools from an MCP, don't bind it.
	// IsRestricted() returns true only when this list is non-empty.
	AllowedTools  []string `json:"allowed_tools"`
	AlwaysInclude []string `json:"always_include,omitempty"`
}

// IsRestricted reports whether the binding limits tool exposure to a specific
// subset. Returns false when AllowedTools is empty, meaning all MCP tools are
// exposed (the default convenience semantics).
func (b *MCPBinding) IsRestricted() bool { return len(b.AllowedTools) > 0 }

// RoleFallback, Role, GroupPolicy, GroupMember and RoleGroup moved to
// role_types.go (file size ratchet).

// ─── System Types ────────────────────────────────────────────────────────

type SandboxConfig struct {
	Mode              string   `json:"mode,omitempty"`
	AllowedWorkspaces []string `json:"allowed_workspaces,omitempty"`
	DockerImage       string   `json:"docker_image,omitempty"`   // image for docker mode (default: python:3.12-slim)
	DockerNetwork     string   `json:"docker_network,omitempty"` // "none" (default) | "host" | custom
	RemoteURL         string   `json:"remote_url,omitempty"`     // URL of remote sandbox service (mode: remote)
	RemoteToken       string   `json:"remote_token,omitempty"`   // Bearer token for remote sandbox auth
}

// RetentionSettings controls dual-mode (headless vs GUI) storage compaction
// and lifecycle retention. See docs/completed/2026-09-17/STORAGE_COMPACTION_DESIGN.md.
type RetentionSettings struct {
	Mode                   string `json:"mode,omitempty"`
	TaskHistoryDays        int    `json:"task_history_days,omitempty"`
	StagingTTLHours        int    `json:"staging_ttl_hours,omitempty"`
	MaxCompletedTasks      int    `json:"max_completed_tasks,omitempty"`
	MaxPromotionAuditLogs  int    `json:"max_promotion_audit_logs,omitempty"`
	AutoVacuumIntervalDays int    `json:"auto_vacuum_interval_days,omitempty"`
	VacuumOnStartup        bool   `json:"vacuum_on_startup,omitempty"`
	// AssetGC controls file-side cleanup of task output directories.
	// "off" = no file cleanup; "staging_only" = only .staging TTL (default);
	// "task_dirs" = identify terminal task dirs older than AssetTTLDays as
	// deletion candidates (does NOT auto-delete — use orchestrator_cleanup_workspace).
	// Invalid values default to "staging_only" (conservative).
	AssetGC string `json:"asset_gc,omitempty"`
	// AssetTTLDays is the minimum age in days for a terminal task dir to be
	// a deletion candidate. Only effective when AssetGC == "task_dirs".
	// Default 365.
	AssetTTLDays int `json:"asset_ttl_days,omitempty"`
	// AssetWarnBytes is the StorePath size threshold for a capacity warning
	// notification. 0 = disabled. Default 5 GiB.
	AssetWarnBytes int64 `json:"asset_warn_bytes,omitempty"`
}

// FeatureFlags holds behavior toggles that were previously env-var-only
// (sync.OnceValue cached, no hot-reload). Migrating them into config.json
// enables hot-reload via StartWatcher. Env vars still override config values
// for backward compatibility (see applySystemDefaults).
//
// See docs/completed/2026-10-17/ENV_MIGRATION_HOT_RELOAD_DESIGN.md.
type FeatureFlags struct {
	Debug                  bool `json:"debug,omitempty"`
	CoreToolsOrderLast     bool `json:"core_tools_order_last,omitempty"`
	DisableForceTool       bool `json:"disable_force_tool,omitempty"`
	DisableEgressRedaction bool `json:"disable_egress_redaction,omitempty"`
	DisableCgroupSandbox   bool `json:"disable_cgroup_sandbox,omitempty"`
	DisablePatternKill     bool `json:"disable_pattern_kill,omitempty"`
	DisableThinking        bool `json:"disable_thinking,omitempty"`
	EvalObs                bool `json:"eval_obs,omitempty"`
	FSOnlyStreakLimit      int  `json:"fs_only_streak_limit,omitempty"`
	// ZeroEffectNudge enables the "declared ok but zero side effects" gate
	// (ADDED 2026-10-21, eval v14). Off by default: the guard is intentionally
	// noisy for tasks whose correct answer IS a read-only query, so it is opt-in
	// per deployment. See core/prompt_constants.go SpawnerZeroEffectMsg.
	ZeroEffectNudge bool `json:"zero_effect_nudge,omitempty"`
	// MidAbandonNudge enables the mid-abandonment gate (A5, eval FINDINGS.md
	// §A5, 2026-10-22): the model started working (read-only calls in the
	// trace), then emitted a PARSEABLE partial and stopped while turns remain.
	// This is the highest-frequency small-model failure mode ("worked to the
	// middle, gave up") that noToolCallsYet and the zero-effect gate are both
	// blind to. Off by default, opt-in per deployment like ZeroEffectNudge.
	// See core/prompt_constants.go SpawnerMidAbandonMsg.
	MidAbandonNudge bool `json:"mid_abandon_nudge,omitempty"`
	// StagnationGraceTurns (ADDED 2026-10-23, obs-layer evidence): how many
	// extra consecutive-repeat turns to tolerate AFTER the output-stagnation
	// hint has already fired, before the hard kill. 0 (default) preserves the
	// historical behaviour exactly — kill on the very next repeat.
	//
	// Why: obs/stagnation.py on the v25 batch found 8/16 runs died by
	// `output_stagnation`, and all 7 of those that died with >=50% of tests
	// passing had complete_task_called=false (notably 6171bbc_1 at 5/7=71.4%).
	// The step was killed while the model still had accumulated work worth
	// submitting, so the bottleneck was judged to be "kill too early" rather
	// than "model too lazy". A positive value gives the model N more turns to
	// break the repeat loop and reach the completion tool.
	//
	// Scope: only the hard kill is postponed; the hint itself still fires at
	// the same turn, so the intervention prompt is unchanged.
	StagnationGraceTurns int `json:"stagnation_grace_turns,omitempty"`
	// WebPowerMode (2026-10-27): enables admin-tier power slash commands
	// (/run, etc.) that mirror orchestrator_* MCP tools. Off by default
	// (fail-safe). Still gated by admin tier. Hot-reloadable.
	WebPowerMode bool `json:"web_power_mode,omitempty"`
}

// ProviderRoutingConfig configures provider routing strategy and telemetry.
// See docs/completed/2026-10-21/PROVIDER_ROUTING_TELEMETRY_DESIGN.md.
type ProviderRoutingConfig struct {
	Strategy              string `json:"strategy,omitempty"`                 // "coherence_first" (default) or "latency_first"
	SlidingWindowSize     int    `json:"sliding_window_size,omitempty"`      // e.g. 100
	P95DegradeThresholdMS int    `json:"p95_degrade_threshold_ms,omitempty"` // e.g. 3000
	CooldownSeconds       int    `json:"cooldown_seconds,omitempty"`         // 429 cooldown in seconds
}

type SystemSettings struct {
	ConfidenceThreshold float64 `json:"confidence_threshold"`
	MaxDecisionOutcomes int     `json:"max_decision_outcomes"`
	MaxContextKeep      int     `json:"max_context_keep"`
	VerifierProvider    string  `json:"verifier_provider,omitempty"`
	VerifierModel       string  `json:"verifier_model,omitempty"`
	// ApprovalExpiry caps how long a human_approval_required decision stays
	// approvable. nil ⇒ default 30m; *0 (or negative) ⇒ never expires (stays
	// pending until approved/rejected). Seconds.
	// See docs/completed/2026-10-24/DECISION_APPROVAL_AUTHORITY_DESIGN.md §7.
	ApprovalExpiry     *int `json:"approval_expiry,omitempty"`
	MaxToolResultChars int  `json:"max_tool_result_chars,omitempty"` // 0 = dynamic from model context window; >0 = explicit override
	// MaxToolSchemaBudgetTokens caps the total size of the tool schemas the
	// router exposes in one step. 0 = router default
	// (core.defaultToolSchemaBudgetTokens). Expressed in tokens rather than a
	// tool count because schema size, not entry count, is what consumes the
	// context window.
	MaxToolSchemaBudgetTokens int `json:"max_tool_schema_budget_tokens,omitempty"`
	MaxToolTurns              int `json:"max_tool_turns,omitempty"`
	MaxSpawnDepth             int `json:"max_spawn_depth,omitempty"`
	// Zero preserves reflection's built-in TTLs; positive values override in seconds.
	DefaultJITTTL             int            `json:"default_jit_ttl"`
	SandboxedMemoryMB         int            `json:"sandboxed_memory_mb"`
	SandboxedCPUSecs          int            `json:"sandboxed_cpu_secs"`
	MaxLogSizeMB              int            `json:"max_log_size_mb"`
	CookbookSyncIntervalHours int            `json:"cookbook_sync_interval_hours,omitempty"`
	CookbookCacheEnabled      bool           `json:"cookbook_cache_enabled,omitempty"`
	SkillSyncIntervalHours    int            `json:"skill_sync_interval_hours,omitempty"` // periodic skill sync interval (default 24h)
	Bookmarks                 []string       `json:"bookmarks,omitempty"`
	ExternalInterceptors      []PluginConfig `json:"external_interceptors,omitempty"`
	SwarmFallbackDelay        int            `json:"swarm_fallback_delay,omitempty"`
	SwarmAgentCount           int            `json:"swarm_agent_count,omitempty"` // audit L1: was hardcoded 5
	DelegationMode            bool           `json:"delegation_mode,omitempty"`
	// DelegationEnvelopeWaitSeconds controls the synchronous envelope delivery
	// window in submit_task/submit_decision. Default 30s (envelope compilation
	// takes 19–26s measured). 0 = disable sync delivery, fall back to
	// get_task_status polling. See ASSET_GC_AND_DELEGATION_R2_REMEDIATION.md §4.2.
	DelegationEnvelopeWaitSeconds int `json:"delegation_envelope_wait_seconds,omitempty"`
	// DelegationAnswerTimeoutSeconds is how long a parked delegation may wait
	// for its answer before get_task_status/wait_task report it as an explicit
	// error. nil ⇒ default 30m; *0 (or negative) ⇒ never report. Seconds. Report
	// only — it does NOT abort the step (Q4-6/O20; the O22 constraint).
	DelegationAnswerTimeoutSeconds *int `json:"delegation_answer_timeout_seconds,omitempty"`
	// DecisionStaleTimeoutSeconds is how long a step_failed decision may wait
	// for a human before get_task_status/wait_task//tasks report it as stale.
	// nil ⇒ default 24h; *0 (or negative) ⇒ never report. Seconds. Report only
	// — the step stays failed and downstream stays blocked (Q5-5, O22).
	DecisionStaleTimeoutSeconds *int `json:"decision_stale_timeout_seconds,omitempty"`
	// NonInteractive enables unattended mode: when a step would block on a
	// decision (step failure, low confidence, max-turns, autonomous abort),
	// the engine auto-selects a conservative default instead of blocking
	// forever. Required for CI/batch eval where no human can resolve
	// decisions. Default false = fully interactive (zero behavior change).
	// human_approval_required is NEVER auto-resolved (deliberate safety gate).
	// E5 fix (2026-10-02).
	NonInteractive bool `json:"non_interactive,omitempty"`
	// AllowCriticalAutoResolve (ADDED 2026-10-17): when NonInteractive is on
	// and this is true, RiskTierCritical decisions are auto-resolved by the
	// decider / conservative defaults instead of hanging forever. Escape valve
	// for CI/batch eval where no human can resolve critical decisions.
	// Default false: critical decisions always wait (safety gate, unchanged).
	// See docs/completed/2026-10-17/CRITICAL_TIER_AUTO_RESOLVE_OVERRIDE_DESIGN.md.
	AllowCriticalAutoResolve bool `json:"allow_critical_auto_resolve,omitempty"`
	// AllowHumanApprovalAutoResolve (ADDED 2026-10-17): when true,
	// human_approval_required decisions in NonInteractive mode are resolved
	// by the decider / conservative default ("abort") instead of hanging.
	// Stricter override than AllowCriticalAutoResolve — bypasses a legal gate.
	// Default false.
	AllowHumanApprovalAutoResolve bool `json:"allow_human_approval_auto_resolve,omitempty"`
	// MemoryBankEnabled controls whether MemoryBank injection (ChatHarness
	// system prompt) and auto-extraction (ReflectionEngine) are active.
	// Default true (backward compatible). Set to false to disable.
	// ADDED 2026-10-17. See docs/completed/2026-10-17/MEMORYBANK_CONTROL_LAYER_DESIGN.md.
	//
	// N4 fix (DELEGATION_HANDOVER_REDESIGN.md §11.1): *bool distinguishes
	// "omitted" (nil → default true) from "explicit false" (&false →
	// preserved). encoding/json handles *bool natively: absent key → nil,
	// false → &false, true → &true. Backward compatible.
	MemoryBankEnabled *bool `json:"memory_bank_enabled,omitempty"`
	// DecisionDeciderRole: when NonInteractive is on and this is set, the engine
	// spawns this role to evaluate each blocked decision and choose an option,
	// instead of falling back to hardcoded conservative defaults. The decider
	// role's Instruction carries domain-specific decision logic. Empty = use
	// conservative defaults (defaultNonInteractiveChoice). E5 delegate strategy.
	DecisionDeciderRole string `json:"decision_decider_role,omitempty"`
	// MaxConsecutiveSkips caps how many decisions in a row can be auto-resolved
	// as "skip" before "skip" is filtered out of options. Prevents silent
	// cascade where every dependent step gets skipped, making decisions
	// effectively useless. 0 = default 3. Only applies when NonInteractive=true.
	MaxConsecutiveSkips int `json:"max_consecutive_skips,omitempty"`
	// ChatMemoryWindowSize controls how many recent turns RollingWindowMemory
	// keeps raw before compressing older turns. 0 = default 10.
	ChatMemoryWindowSize int `json:"chat_memory_window_size,omitempty"`
	// ChatMemoryMaxTokens sets an optional token budget for chat history.
	// When > 0, oldest messages are dropped when the budget is exceeded.
	// 0 = no token budget (disabled).
	ChatMemoryMaxTokens int `json:"chat_memory_max_tokens,omitempty"`
	// ChatMemoryItemTTL is how long an archived chat turn survives, as a Go duration
	// string ("2160h" = 90 days, "0" = keep forever). Empty means the default.
	//
	// The archive's TTL sweep has always existed; before this field nothing on the
	// chat side produced a TTL, so chat memory was the one kind that never expired.
	ChatMemoryItemTTL string `json:"chat_memory_item_ttl,omitempty"`
	// ChatMaxOutputTokens sets the max output tokens per LLM call in the chat
	// agent loop. 0 = default 2048. (ADDED 2026-10-28: previously hardcoded
	// to 2048 with no config wiring — harness-bench report §4.1.)
	ChatMaxOutputTokens int `json:"chat_max_output_tokens,omitempty"`
	// ChatMaxTurns caps the chat loop alone; 0 falls back to max_tool_turns, then 50.
	// Wake reserve fields keep parent turns available; 0 uses package defaults,
	// and a NEGATIVE value on either knob disables the reserve outright
	// (off switch — before this, 0 silently meant "use default").
	ChatMaxTurns     int     `json:"chat_max_turns,omitempty"`
	WakeReserve      int     `json:"wake_reserve,omitempty"`
	WakeReserveRatio float64 `json:"wake_reserve_ratio,omitempty"`
	// UserProfileIndexerThreshold is the number of new user messages that
	// triggers an immediate flush of the user-profile indexer. 0 = default 10.
	// Spec: docs/completed/2026-11-27/USER_PROFILE_INCREMENTAL_INDEXER.md §3
	UserProfileIndexerThreshold int `json:"user_profile_indexer_threshold,omitempty"`
	// UserProfileIndexerInterval is the fallback flush interval for the
	// user-profile indexer (e.g. "1h", "30m"). Empty = default "1h".
	// The timer only fires when there are pending (unprocessed) messages;
	// zero pending → skip. Spec: docs/completed/2026-11-27/USER_PROFILE_INCREMENTAL_INDEXER.md §3
	UserProfileIndexerInterval string `json:"user_profile_indexer_interval,omitempty"`
	// ReadinessGateSoft softens the delegation readiness gate language from
	// "NEVER blindly delegate" to a suggestion. Set true for weak models (≤7B)
	// that over-apply the hard rule and ask excessive clarifying questions
	// instead of acting. Default false = strict (for strong models).
	ReadinessGateSoft bool `json:"readiness_gate_soft,omitempty"`
	// RequireWriteReason makes the write-reflection gate (#19) a hard veto
	// instead of a nudge.
	//
	// The gate's purpose (see core/spawner.go) is to nudge the model into
	// reflecting before it writes. Measured on a 4B model (eval §8.51.4-7,
	// airline task 7): three rounds of prompt rewriting failed to get the
	// model to supply a well-formed `_reason` argument, and the cost of
	// continuing to block was that the write NEVER happened (Write Actions
	// 0/3 in every arm). Default false = record the nudge, let the write
	// proceed. Set true to restore hard blocking (e.g. when an external
	// orchestrator does the authorization).
	RequireWriteReason bool `json:"require_write_reason,omitempty"`
	// DedupHardCap is the reason-blind ceiling for identical calls inside one
	// step (#11). Default 5 when unset.
	//
	// #11's reflection gate lets a model that supplies `_reason` retry, on the
	// theory that articulating why interrupts blind repetition. That is
	// guidance, and guidance must not be able to remove the ceiling it is
	// attached to: on 4fab96f_3 a model that learned `_reason` re-read the same
	// page 24 times in one step with no check firing at all. This cap counts
	// canonical arguments (control args excluded) and cannot be lifted by any
	// argument the model writes. See docs/54 §5.18.
	DedupHardCap             int             `json:"dedup_hard_cap,omitempty"`
	RefBasedHandoffThreshold int64           `json:"ref_based_handoff_threshold,omitempty"`
	AntiSlop                 AntiSlopConfig  `json:"anti_slop,omitempty"`
	StagingEnabled           bool            `json:"staging_enabled,omitempty"`
	Telemetry                TelemetryConfig `json:"telemetry,omitempty"`
	DefaultTaskTokenBudget   int64           `json:"default_task_token_budget,omitempty"`
	ExperienceGraphBudget    int             `json:"experience_graph_budget,omitempty"`
	StagingRetentionHours    int             `json:"staging_retention_hours,omitempty"`
	// MaxConcurrentSteps caps the number of steps that may execute in parallel
	// within a single task graph (audit finding M4). Defaults to 10 if unset.
	MaxConcurrentSteps      int `json:"max_concurrent_steps,omitempty"`
	MaxTaskChars            int `json:"max_task_chars,omitempty"`
	ToolRepetitionThreshold int `json:"tool_repetition_threshold,omitempty"`
	// Reranker configures the optional System One experience reranker.
	// When BaseURL is empty, the reranker is disabled and retrieval
	// uses coarse tier ranking only (graceful degradation).
	Reranker RerankerConfig `json:"reranker,omitempty"`
	// SystemOne configures the optional System One decision model for
	// decision gate, tool router, and failure classification. When BaseURL
	// is empty, all three points use their existing fallback logic
	// (graceful degradation — zero behavior change).
	SystemOne SystemOneConfig `json:"systemone,omitempty"`
	// AllowedOrigins restricts CORS to these origins (audit S-M4). If empty,
	// defaults to "*" for backward compat (single-machine). Set to explicit
	// origins (e.g. ["https://app.example.com"]) for multi-tenant deployments.
	AllowedOrigins []string      `json:"allowed_origins,omitempty"`
	Sandbox        SandboxConfig `json:"sandbox,omitempty"`
	// EnableAutoRepair controls the VDA self-healing path in HealthCheckInterceptor.
	// When false (default), missing MCP dependencies are logged and degraded
	// without executing any local fix scripts. When true, the interceptor will
	// attempt to run scripts/fix/fix_<cmd>.{sh,bat} if present.
	// This is a safety gate: auto-executing shell scripts in the routine task
	// path is the same risk class as F25/F26 (unattended code execution).
	EnableAutoRepair bool `json:"enable_auto_repair,omitempty"`
	// FMCWeakModel names a registered provider (a key in Registry.Providers)
	// to use as the "weak model" for FMC (Failure Mode Classification) batch
	// backfilling (ExperienceStore.RunFMCBatch). Opt-in: when empty (the
	// default), the FMC batch ticker (core/fmc_ticker.go) does not run at
	// all. A cheap/fast model is intended here (e.g. GPT-4o-mini, Gemini
	// Flash), not the primary task-execution provider -- see
	// docs/completed/2026-09-06/architecture/FMC_DESIGN.md §4.2/§8 (Phase 2).
	FMCWeakModel string `json:"fmc_weak_model,omitempty"`
	// StaleTaskAutoFailHours is how long a running task may go without any
	// progress (no status change, no step status change, no retry count
	// change) before being auto-failed with GraphFailed. nil ⇒ default 24h;
	// *0 (or negative) ⇒ disabled. Hours. Unlike the stale_decision_report
	// (Q5-5, report-only), this actually changes the task status to failed.
	StaleTaskAutoFailHours *int `json:"stale_task_auto_fail_hours,omitempty"`

	// LogRetentionDays controls how many days of log files to keep before
	// automatic purge. Default 7. Applies to both structured JSONL logs and
	// the rotating app.log capture. 0 = use default.
	LogRetentionDays int `json:"log_retention_days,omitempty"`

	// LogTotalSizeCapMB is the total size cap for the log directory in MB.
	// When exceeded, oldest compressed log files are removed first.
	// Default 1024 (1GB). 0 = use default.
	LogTotalSizeCapMB int `json:"log_total_size_cap_mb,omitempty"`

	// FMCBatchIntervalHours controls how often the FMC batch ticker runs.
	// Defaults to 6 hours if unset/zero, matching the design doc's guidance.
	FMCBatchIntervalHours int                `json:"fmc_batch_interval_hours,omitempty"`
	Notifications         NotificationConfig `json:"notifications,omitempty"`
	BudgetGate            BudgetGateConfig   `json:"budget_gate,omitempty"`
	Retention             RetentionSettings  `json:"retention,omitempty"`
	// OutputDir overrides the default "outputs" directory for task output.
	// When empty (the default), "outputs" is used. Relative to project root.
	OutputDir string `json:"output_dir,omitempty"`

	// WarmContextBudgetTokens (ADDED 2026-10-10): token budget for the
	// Warm layer in PromptAssembler (ActiveContextAssembler). Default 2000.
	// See docs/completed/CONTEXT_ARCHIVE_TOPIC_SEGMENTATION_DESIGN.md §5.
	WarmContextBudgetTokens int `json:"warm_context_budget_tokens,omitempty"`
	// WarmContextEmbedEnabled (ADDED 2026-10-10): when true, the Warm layer
	// uses vector recall via the embedding client from ContextHub. When
	// false, degrades to keyword matching. Default true.
	WarmContextEmbedEnabled bool `json:"warm_context_embed_enabled,omitempty"`

	// APIKeys enables named-key authentication with per-key owner identity.
	// When empty (the default), behavior is identical to legacy env-var keys:
	// every caller resolves to OwnerID="" and all ownership checks are no-ops.
	APIKeys []NamedAPIKey `json:"api_keys,omitempty"`

	// Hooks are config-driven automated habits/rules that fire at specific
	// lifecycle points (chat and DAG). See docs/completed/2026-09-28/UNIFIED_HOOK_ARCHITECTURE_DESIGN.md.
	// Each hook declares a point, script path, timeout, and optional filter.
	Hooks []HookConfig `json:"hooks,omitempty"`

	// CommandGuards (ADDED 2026-11-08): external scripts that inspect and
	// can block commands before execution. Closes bypass paths in
	// execute_code and RunViaTempScript. See docs/completed/2026-11-08/COMMAND_GUARD_PLUGIN_DESIGN.md.
	CommandGuards []CommandGuardConfig `json:"command_guards,omitempty"`

	// WorkspacePolicy (ADDED 2026-10-13): tier-gated workspace scope.
	// When Enabled, Public tier callers have workspace_root forced to
	// a session sandbox; Admin/local callers are unaffected.
	// See docs/completed/2026-10-21/TIER_GATED_WORKSPACE_SCOPE_DESIGN.md.
	WorkspacePolicy WorkspacePolicyConfig `json:"workspace_policy,omitempty"`

	// FeatureFlags (ADDED 2026-10-17): behavior toggles migrated from env vars.
	// Hot-reloadable via StartWatcher. Env vars override for backward compat.
	// See docs/completed/2026-10-17/ENV_MIGRATION_HOT_RELOAD_DESIGN.md.
	FeatureFlags FeatureFlags `json:"feature_flags,omitempty"`

	// CriticalRiskKeywords / ModerateRiskKeywords (ADDED 2026-10-18):
	// override the keyword lists used by schemas.DetermineRiskTier.
	// Empty = use engine defaults (browser/image/generate/... for critical,
	// patch/refactor/build/test for moderate). Set explicitly to customize
	// risk classification per deployment without engine changes.
	// See schemas.SetRiskTierKeywords.
	CriticalRiskKeywords []string `json:"critical_risk_keywords"`
	ModerateRiskKeywords []string `json:"moderate_risk_keywords"`
	// SanitizerEnabled (ADDED 2026-10-18; tri-state 2026-12-22): enables
	// bidirectional PII tokenization on the provider path. When on, secrets in
	// prompts (API keys, tokens) are replaced with [REDACTED_N] before sending to
	// the provider and restored in responses. Required when the provider routes
	// through an untrusted third-party relay pool.
	//
	// A *bool, not a bool: the default is now ON, and with a plain bool a config
	// that says "sanitizer_enabled": false decodes to the same value as "not
	// mentioned", so JSON could not turn it off. nil = default, &false = off.
	// Same shape and reasoning as MemoryBankEnabled / MemoryBankEnabledEffective.
	SanitizerEnabled *bool `json:"sanitizer_enabled,omitempty"`

	// SanitizerTrustedProviders (ADDED 2026-12-22): provider names exempt from
	// tokenization. For direct or local endpoints (ollama, llama.cpp, a
	// same-machine gateway) the downstream is not a third party, and masking
	// emails/phones there only degrades the answer. Matched against
	// ProviderConfig.Provider.
	SanitizerTrustedProviders []string `json:"sanitizer_trusted_providers,omitempty"`

	// EnablePlannerFirst (ADDED 2026-10-18): enables tier 1(b) planning —
	// a `task_planner` spawn BEFORE any step exists, whose DAG replaces the
	// caller's single step. Off by default; see docs 52-planner-wiring-design.md
	// §8.5 for why AppWorld must keep it off until the tool-catalog question
	// is settled.
	EnablePlannerFirst bool `json:"enable_planner_first,omitempty"`

	// LazyDiscovery (ADDED 2026-10-20): when true, tools/list discovery for
	// stdio MCPs runs lazily inside ToolRouter.Route on first access (when
	// AvailableTools is empty), instead of eagerly in spawner_prepare.go.
	// Default false: eager discovery (backward compatible).
	// See docs/completed/2026-10-30/TWO_LAYER_SCOPED_DISCOVERY_DESIGN.md §10 Phase 2.
	LazyDiscovery bool `json:"lazy_discovery,omitempty"`

	// ProviderRouting (ADDED 2026-10-21): configures provider routing strategy
	// and telemetry. See docs/completed/2026-10-21/PROVIDER_ROUTING_TELEMETRY_DESIGN.md.
	ProviderRouting ProviderRoutingConfig `json:"provider_routing,omitempty"`

	// RejectSimpleTasks (ADDED 2026-10-20): when true, validateTaskComplexity
	// rejects single-step local tasks that have no additional skills or MCPs.
	// Default false (opt-in): the Smart Routing Fast-Path
	// (scheduler_submit.go:249) already handles single-step dependency-free
	// tasks with near-zero scheduling overhead (minimal graph entry + Spawn,
	// no DAG construction, no manifest, no run() loop), so the previous
	// hardcoded rejection blocked those tasks from reaching FastPath. The
	// guard is preserved as an opt-in for local (llama.cpp/vLLM) deployments
	// where operators want to prevent orchestrator misuse as a plain shell
	// (e.g. submitting {"execute_code": "rm -rf /"}). Remote API deployments
	// are never affected by this flag regardless of setting.
	// See §3.4 of docs/completed/2026-10-30/TWO_LAYER_SCOPED_DISCOVERY_DESIGN.md.
	RejectSimpleTasks bool `json:"reject_simple_tasks,omitempty"`
	// PlannerTimeoutSecs bounds the planner spawn (0 => 90s default).
	// A 60s hard limit proved too tight for a planner reading a large tool
	// catalog on a slow endpoint.
	PlannerTimeoutSecs int `json:"planner_timeout_secs,omitempty"`
	// PlannerMaxSteps bounds the produced DAG (0 => parser default 12).
	PlannerMaxSteps int `json:"planner_max_steps,omitempty"`
	// PlannerMaxOutputTokens bounds the planner's own answer length
	// (0 => 8192). The plan is a structured document, so it needs markedly more
	// room than a prose answer: measured 2026-10-19, a 6-step plan hit the
	// engine's hard-coded 4096-token cap mid-tool-name, and the salvaged
	// fragment ("venmo__") failed the whole plan as an unknown tool.
	PlannerMaxOutputTokens int `json:"planner_max_output_tokens,omitempty"`

	// DefaultSpawnOutputTokens overrides the response cap for step spawns that
	// do not set their own (0 => 8192).
	//
	// This cap covers EVERYTHING the model emits, and on a thinking model that
	// includes reasoning tokens, which produce no visible output at all.
	// Measured 2026-10-20 on gemini-3-flash-preview via an OpenAI-compatible
	// gateway: three responses hit the old 4096 cap at 4068/4069/3932
	// completion tokens, and the last of them emitted ZERO characters of text
	// and ZERO tool calls — the entire budget went to reasoning. The step then
	// spun on a repeated tool call until the Sieve loop guard aborted it, so a
	// cap that looked like a prose limit silently became a correctness bug.
	//
	// Raise it for models with long chains of thought; lower it for small local
	// models where an oversized cap invites rambling. Operators tuning a
	// thinking model should also check whether reasoning is a large share of
	// completion tokens — the output_truncated event reports visible_chars and
	// tool_calls so a reasoning-dominated truncation is distinguishable from a
	// genuinely long answer.
	DefaultSpawnOutputTokens int `json:"default_spawn_output_tokens,omitempty"`

	// IntentShiftBranchingEnabled (ADDED 2026-10-25) toggles the semantic
	// intent-shift auto-branching path of the context tree (behavior contract
	// B11). nil or true = enabled: in addition to the pre-existing "new task"
	// heuristic, a cosine-similarity drop between the current node's cached
	// embedding and the step's cached embedding also branches. false =
	// heuristic only, exactly the pre-2026-10-25 behavior.
	// See docs/completed/2026-10-26/CONTEXT_TREE_INTENT_SHIFT_BRANCHING_DESIGN.md §3.2.
	IntentShiftBranchingEnabled *bool `json:"intent_shift_branching_enabled,omitempty"`
	// IntentShiftThreshold (ADDED 2026-10-25) is the cosine-similarity floor
	// for semantic branching: score < threshold ⇒ intent shift ⇒ branch.
	// 0 = built-in default (0.20, same order as SegmentManager's
	// segmentSealThreshold — deliberately conservative so only a real drift
	// forks the tree). Only consulted when IntentShiftBranchingEnabled is
	// true and both cached embeddings are usable.
	IntentShiftThreshold float64 `json:"intent_shift_threshold,omitempty"`

	// UpstreamSummarizer (ADDED 2026-10-28) controls semantic compression
	// of upstream context before side-loading in applyRefBasedHandoff.
	// When Enabled=false (default), behavior is unchanged (placeholder
	// summary). See docs/completed/2026-10-30/UPSTREAM_CONTEXT_SUMMARIZER_DESIGN.md.
	UpstreamSummarizer UpstreamSummarizerConfig `json:"upstream_summarizer,omitempty"`

	// OversightMode (ADDED 2026-10-28) controls admin oversight for Live
	// Co-pilot shared sessions. "off" (default) = no oversight, "observe" =
	// admin can see shared sessions, "approve" = admin must approve actions.
	// See docs/completed/2026-10-30/LIVE_COPILOT_SHARED_SESSION_DESIGN.md.
	OversightMode string `json:"oversight_mode,omitempty"`

	// DiscoverySources (ADDED 2026-11-09) configures external discovery
	// sources for skills and MCPs. Each source has a name, type, kind
	// (skill/mcp), and source-specific params. Sources are fetched on
	// startup and periodically (see DiscoverySyncIntervalHours).
	// See docs/completed/2026-11-13/DISCOVERY_SOURCE_ARCHITECTURE_DESIGN.md.
	DiscoverySources []DiscoverySourceConfig `json:"discovery_sources,omitempty"`

	// DiscoverySyncIntervalHours (ADDED 2026-11-09) controls how often
	// discovery sources are re-fetched. Default 24h. 0 = only on startup.
	DiscoverySyncIntervalHours int `json:"discovery_sync_interval_hours,omitempty"`
}

// DiscoverySourceConfig configures a single external discovery source.
// See docs/completed/2026-11-13/DISCOVERY_SOURCE_ARCHITECTURE_DESIGN.md §4.3.
type DiscoverySourceConfig struct {
	Name    string            `json:"name"`              // human-readable identifier
	Type    string            `json:"type"`              // "github" | "http" | "local"
	Kind    string            `json:"kind"`              // "skill" | "mcp"
	URL     string            `json:"url,omitempty"`     // for "github" and "http" types
	Path    string            `json:"path,omitempty"`    // for "local" type
	Headers map[string]string `json:"headers,omitempty"` // optional auth headers for HTTP sources
	// Trusted controls the ingestion path: trusted sources register directly;
	// untrusted sources stage in PendingSkills (skills) or apply admin_only
	// mount policy (MCPs). Default false (untrusted). Local sources are
	// always treated as trusted regardless of this field.
	Trusted bool `json:"trusted,omitempty"`
}

// UpstreamSummarizerConfig controls upstream context semantic compression
// before side-loading. Enabled=false (default) keeps existing behavior.
// See docs/completed/2026-10-30/UPSTREAM_CONTEXT_SUMMARIZER_DESIGN.md §2.4.
type UpstreamSummarizerConfig struct {
	Enabled            bool   `json:"enabled,omitempty"`
	Mode               string `json:"mode,omitempty"`                  // "deterministic" (default) | "llm" | "hybrid"
	BudgetChars        int    `json:"budget_chars,omitempty"`          // default 2000
	MinPayloadBytes    int    `json:"min_payload_bytes,omitempty"`     // skip summarization below this; default = threshold/2
	LLMProvider        string `json:"llm_provider,omitempty"`          // mode=llm only
	LLMModel           string `json:"llm_model,omitempty"`             // mode=llm only
	MaxLLMPayloadBytes int    `json:"max_llm_payload_bytes,omitempty"` // llm mode cap; over-limit degrades to deterministic
}

// WorkspacePolicyConfig configures tier-gated workspace scope resolution.
// See docs/completed/2026-10-21/TIER_GATED_WORKSPACE_SCOPE_DESIGN.md §3.6.
type WorkspacePolicyConfig struct {
	Enabled            bool                      `json:"enabled,omitempty"`
	SessionSandboxBase string                    `json:"session_sandbox_base,omitempty"`
	AllowedRoots       []string                  `json:"allowed_roots,omitempty"`
	PerOwner           map[string]PerOwnerPolicy `json:"per_owner,omitempty"`
}

// PerOwnerPolicy allows per-owner workspace root overrides.
type PerOwnerPolicy struct {
	AllowedRoots     []string `json:"allowed_roots,omitempty"`
	AllowAdminBypass bool     `json:"allow_admin_bypass,omitempty"`
}

// RerankerConfig configures the optional System One experience reranker.
// When BaseURL is empty, the reranker is disabled and retrieval uses
// coarse tier ranking only (graceful degradation — zero behavior change).
//
// Example config.json:
//
//	"system": {
//	  "reranker": {
//	    "base_url": "http://127.0.0.1:8000",
//	    "model": "laya"
//	  }
//	}
type RerankerConfig struct {
	BaseURL string `json:"base_url,omitempty"` // SystemOne/Jev/Laya endpoint (e.g. http://127.0.0.1:8000)
	Model   string `json:"model,omitempty"`    // model name (e.g. "laya", "jev")
	APIKey  string `json:"api_key,omitempty"`  // bearer token (optional for local self-hosted)
}

// SystemOneConfig configures the optional System One decision model for
// three internal decision points: decision gate (NonInteractive mode),
// tool router (semantic scoring), and failure classification (transient
// refinement). Each point is independently toggleable. When BaseURL is
// empty or the specific enable flag is false, the point uses its existing
// fallback logic (graceful degradation — zero behavior change).
//
// Example config.json:
//
//	"system": {
//	  "systemone": {
//	    "base_url": "http://127.0.0.1:8000",
//	    "model": "jev",
//	    "enable_decision_gate": true,
//	    "enable_tool_router": true,
//	    "min_confidence": 0.5
//	  }
//	}
type SystemOneConfig struct {
	BaseURL               string `json:"base_url,omitempty"`
	Model                 string `json:"model,omitempty"`
	APIKey                string `json:"api_key,omitempty"`
	Envelope              string `json:"envelope,omitempty"` // "" | "cloudflare" | "gemini" (Gemini Decisions API, 2026-11-18)
	EnableDecisionGate    bool   `json:"enable_decision_gate,omitempty"`
	EnableToolRouter      bool   `json:"enable_tool_router,omitempty"`
	EnableFailureClassify bool   `json:"enable_failure_classify,omitempty"`
	EnableSieve           bool   `json:"enable_sieve,omitempty"`
	// EnablePIIJudge turns System One into the semantic PII judge behind the
	// egress sanitizer (pkg/gateway/pii_judge.go): the regex table keeps catching
	// things with a SHAPE, and this answers the question it cannot — "is this
	// text personal data?" — for names, addresses and customer codes.
	//
	// ADDITIVE and off by default (2026-12-23): when the model is unreachable,
	// slow, or unsure, the masked regex result stands. Nothing about a task's
	// success may depend on the judge answering.
	//
	// It needs no separate trusted-provider list: a provider listed in
	// sanitizer_trusted_providers never reaches the masking path at all, so the
	// judge is not consulted for it either (the gate is reused, not duplicated).
	EnablePIIJudge bool    `json:"enable_pii_judge,omitempty"`
	MinConfidence  float64 `json:"min_confidence,omitempty"`
}

// CommandGuardConfig, HookConfig, HookFilter, PluginPermissions and
// PluginConfig moved to plugin_types.go (file size ratchet).

// NamedAPIKey pairs a bearer token with an owner identity and tier.
// When APIKeys is configured, tieredBearerAuth resolves the presented token
// against this list and propagates OwnerID via tools.AuthOwnerKey.
// OutputDirOrDefault returns the configured output directory or "outputs" if unset.
func (s *SystemSettings) OutputDirOrDefault() string {
	if s != nil && s.OutputDir != "" {
		return s.OutputDir
	}
	return "outputs"
}

// MemoryBankEnabledEffective returns the effective MemoryBankEnabled value.
// nil (omitted in config) → true (backward-compatible default);
// &false (explicit false) → false (preserved, not overridden by loader);
// &true (explicit true) → true.
// N4 fix (DELEGATION_HANDOVER_REDESIGN.md §11.1).
func (s *SystemSettings) MemoryBankEnabledEffective() bool {
	if s == nil || s.MemoryBankEnabled == nil {
		return true
	}
	return *s.MemoryBankEnabled
}

// GroupBehaviorConfig, GroupTriggerConfig, ConsiderRespondConfig,
// GroupObserveConfig and PersonalityConfig moved to group_behavior_types.go
// (file size ratchet).
