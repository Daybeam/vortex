package config

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/daybeam/vortex/schemas"
)

// Registry is the in-memory, thread-safe representation of config.json.
type Registry struct {
	Mu                       sync.RWMutex
	configPath               string
	DefaultProvider          string
	DefaultEmbeddingProvider string
	GlobalFallback           []ProviderConfig
	Providers                map[string]*ProviderConfig
	Skills                   map[string]*Skill
	PendingSkills            map[string]*Skill // staging for unverified external skills (TODO-4: not discoverable until promoted)
	MCPs                     map[string]*MCPDef
	Roles                    map[string]*Role
	SOPs                     map[string]*schemas.SOP
	RoleGroups               map[string]*RoleGroup
	System                   SystemSettings
	ProviderHealth           map[string]*ProviderHealth
	ExternalRuntimes         ExternalRuntimes
	EnableDynamicRoleGen     bool
	EnableEphemeralRoleGen   bool
	RequirePlanReview        bool
	SwarmModeEnabled         bool
	StepPlan                 StepPlanConfig
	ACP                      ACPConfig
	Channels                 map[string]json.RawMessage
	RoleCookbookSource       string
	RoleCookbookSources      map[string]string
	SkillSyncSources         map[string]string // trusted repos for periodic skill sync, e.g. {"general": "mattpocock/skills"}
	SkillsDir                string
	RolesDir                 string
	GroupBehavior            map[string]map[string]GroupBehaviorConfig
	DynamicMCPs              map[string]*MCPDef // In-memory JIT tools
	Secrets                  SecretProvider
	// Layout is the agent-writable navigation declaration (AG-4). Nil means the
	// built-in DefaultLayout(); see config/layout.go.
	Layout            *Layout
	EnvCapabilities   []string
	PromptOverrides   PromptOverrides

	splitLayout   *SplitLayout
	splitLayoutMu sync.RWMutex

	// reloadCallbacks are invoked after a successful config hot-reload
	// (loadWithFallback). Used to re-wire config-dependent components
	// like the System One reranker without restarting the process.
	reloadCallbacks []func()

	// onMCPChanged is called after a successful reload when MCP definitions
	// changed (schema fingerprint differs). Receives the list of changed MCP IDs.
	// Set by Spawner to evict stale MCP clients. Nil = no-op (backward compatible).
	onMCPChanged  func(mcpIDs []string)
	changedMCPIDs []string // collected during loadLocked, consumed by loadWithFallback

	// envReloadHook is called by StartWatcher when the .env file changes,
	// before loadWithFallback. The hook should re-read .env into os.Environ
	// (e.g. loadDotEnvForReload). Must be set before StartWatcher starts.
	// See docs/completed/2026-10-17/ENV_MIGRATION_HOT_RELOAD_DESIGN.md §change 5.
	envReloadHook func()

	loadedModTime    time.Time
	loadedSize       int64
	loadedSnapshotMu sync.RWMutex

	// watcherWg tracks the config watcher goroutine so StopWatcher can wait
	// for it to fully exit after context cancellation (audit LEAK-2).
	watcherWg sync.WaitGroup

	wal           *WAL
	compactor     *Compactor
	walCheckpoint string // last WAL commit ID reflected in the loaded/persisted snapshot; see Config.WALCheckpoint
}

// OnReload registers a callback to be invoked after a successful config
// hot-reload. Callbacks run in registration order, without holding Mu
// (they must not mutate the registry directly). Safe to call before
// StartWatcher; callbacks fire on the watcher goroutine.
func (r *Registry) OnReload(f func()) {
	r.Mu.Lock()
	defer r.Mu.Unlock()
	r.reloadCallbacks = append(r.reloadCallbacks, f)
}

// SetOnMCPChanged registers a callback invoked after a successful reload
// when MCP definitions changed (schema fingerprint differs). The callback
// receives the list of changed MCP IDs, allowing callers to evict stale
// MCP clients. Nil-safe: unset = no-op.
func (r *Registry) SetOnMCPChanged(f func(mcpIDs []string)) {
	r.Mu.Lock()
	defer r.Mu.Unlock()
	r.onMCPChanged = f
}

// SetEnvReloadHook sets a function called by StartWatcher when the .env
// file changes, before loadWithFallback. The hook should re-read .env
// into os.Environ (e.g. loadDotEnvForReload). Must be called before
// StartWatcher starts.
// See docs/completed/2026-10-17/ENV_MIGRATION_HOT_RELOAD_DESIGN.md §change 5.
func (r *Registry) SetEnvReloadHook(hook func()) {
	r.Mu.Lock()
	defer r.Mu.Unlock()
	r.envReloadHook = hook
}

// ProviderHealth tracks the reliability of a specific provider.
type ProviderHealth struct {
	LastFailure    time.Time
	FailureCount   int
	CircuitOpened  bool
	CooldownUntil  time.Time
	WasCoolingDown bool // tracks cooldown→recovery transition (admin lifecycle §3.2)
}

// GetWorkspacePolicy returns the WorkspacePolicy that applies to ownerID.
//
// audit O3 (2026-11-04): PerOwner was declared by the tier-gated design and then
// ignored, so every owner received the global roots and the per-tenant half of
// TIER_GATED_WORKSPACE_SCOPE_DESIGN §3.6 never applied to anything. The merge may
// only narrow. Consumers read an empty AllowedRoots as "no whitelist → allow"
// (core/scheduler_submit.go:976), so an override is honoured root-by-root, and a
// root that escapes the global list is dropped rather than becoming the whole
// list. When the global list is empty the override is itself the narrowing.
// Returns nil when workspace policy is disabled.
func (r *Registry) GetWorkspacePolicy(ownerID string) *WorkspacePolicyConfig {
	r.Mu.RLock()
	defer r.Mu.RUnlock()
	if !r.System.WorkspacePolicy.Enabled {
		return nil
	}
	// Return a copy so callers can't mutate the registry's config. The struct
	// copy alone shared the slice, so this copies the roots as well.
	policy := r.System.WorkspacePolicy
	policy.AllowedRoots = append([]string(nil), policy.AllowedRoots...)
	if ownerID == "" {
		return &policy // local / unattributed caller: global policy, unchanged
	}
	per, ok := policy.PerOwner[ownerID]
	if !ok || len(per.AllowedRoots) == 0 {
		return &policy
	}
	narrowed := make([]string, 0, len(per.AllowedRoots))
	for _, root := range per.AllowedRoots {
		if len(policy.AllowedRoots) == 0 || withinAnyRoot(policy.AllowedRoots, root) {
			narrowed = append(narrowed, root)
		}
	}
	if len(narrowed) > 0 {
		policy.AllowedRoots = narrowed
	}
	// Other owners' overrides are not this caller's business.
	policy.PerOwner = nil
	return &policy
}

// withinAnyRoot reports whether root is one of allowed or sits below it.
// Same containment rule as validateWorkspaceScope, so an override can never
// authorise a path the global list would not.
func withinAnyRoot(allowed []string, root string) bool {
	cleanRoot := filepath.Clean(root)
	for _, a := range allowed {
		cleanAllowed := filepath.Clean(a)
		if cleanRoot == cleanAllowed ||
			strings.HasPrefix(cleanRoot, cleanAllowed+string(filepath.Separator)) {
			return true
		}
	}
	return false
}
