package config

import (
	"os"
	"strconv"
	"strings"
)

// Defaults policy: what the registry must look like when config.json omits a
// field, and which fields an env var may still override afterwards.
//
// Split out of loader.go. The loader itself is about reading, validating and
// merging what is on disk; this file answers "and if it is not there?". Keeping
// them apart puts the precedence order in one place: bootstrapDefaultsLocked
// (no config at all) -> loadLocked assigns the file -> applySystemDefaults
// fills the gaps and applies the env overrides.
func (r *Registry) bootstrapDefaultsLocked() {
	r.DefaultProvider = "default"
	r.Providers["default"] = &ProviderConfig{
		Provider:  "anthropic",
		Model:     "claude-sonnet-4-20250514",
		APIKeyEnv: "ANTHROPIC_API_KEY",
		PoolID:    "default",
	}
	// D6 fix (DELEGATION_HANDOVER_REDESIGN.md §10.2): fill zero-value fields
	// instead of full struct reassignment. The old code did
	// `r.System = SystemSettings{...}` which wiped config.json values (e.g.,
	// delegation_mode) that were already set before bootstrap was called.
	// This preserves any non-zero values already in r.System.
	if r.System.ConfidenceThreshold == 0 {
		r.System.ConfidenceThreshold = 0.7
	}
	if r.System.MaxDecisionOutcomes == 0 {
		r.System.MaxDecisionOutcomes = 2000
	}
	if r.System.MaxContextKeep == 0 {
		r.System.MaxContextKeep = 100
	}
	if r.System.SandboxedMemoryMB == 0 {
		r.System.SandboxedMemoryMB = 256
	}
	if r.System.SandboxedCPUSecs == 0 {
		r.System.SandboxedCPUSecs = 30
	}
	if r.System.MaxLogSizeMB == 0 {
		r.System.MaxLogSizeMB = 100
	}
	if r.System.DefaultTaskTokenBudget == 0 {
		r.System.DefaultTaskTokenBudget = 200000
	}
	// N4 fix: only default to true when unset (nil). Explicit false from
	// user config is preserved — the *bool pointer distinguishes "omitted"
	// from "explicit false". See DELEGATION_HANDOVER_REDESIGN.md §11.1.
	if r.System.MemoryBankEnabled == nil {
		t := true
		r.System.MemoryBankEnabled = &t
	}
	r.EnableDynamicRoleGen = true
	r.EnableEphemeralRoleGen = true
	// FIX (2026-09-03): restored, dropped during the loader.go split -- without
	// this, EnableDynamicRoleGen/EnableEphemeralRoleGen being true by default
	// on a fresh install has no cookbook source to actually generate a role
	// from, reverting a fresh install to the pre-F16 "no cookbook source
	// configured" failure state that the 07-31 addendum specifically verified
	// fixed end-to-end.
	r.RoleCookbookSources = map[string]string{
		"claude":  "github:anthropics/anthropic-cookbook",
		"gemini":  "github:google-gemini/cookbook",
		"default": "github:anthropics/anthropic-cookbook",
	}
	r.registerStandardSkillsLocked()
}

// suppressRoleGenInDelegationMode enforces delegation mode's zero-outcall
// contract on the role-resolution path.
//
// LogInterceptor (core/builtin_interceptors.go) runs BEFORE tryDelegationMode
// and, when a step's role is missing, checks EnableEphemeralRoleGen /
// EnableDynamicRoleGen to decide whether to call provider.Complete(). Both
// default to true on the bootstrap path, so without this a delegation-mode
// deployment would still spend a model call just to build a prompt envelope —
// the one thing delegation mode exists to avoid. Falling through to
// tryDefaultRoleFallback (orchestrator_default) is enough: delegation only
// needs a role to shape the envelope, not a generated one.
//
// Idempotent and cheap; called from applySystemDefaults (covers the no-config
// and bootstrap paths) and again after loadLocked's cfg assignments (covers
// the normal config path, where those assignments would undo it).
func (r *Registry) suppressRoleGenInDelegationMode() {
	if !r.System.DelegationMode {
		return
	}
	r.EnableEphemeralRoleGen = false
	r.EnableDynamicRoleGen = false
}

func (r *Registry) applySystemDefaults() {
	if r.System.ConfidenceThreshold == 0 {
		r.System.ConfidenceThreshold = 0.7
	}
	if r.System.MaxDecisionOutcomes == 0 {
		r.System.MaxDecisionOutcomes = 2000
	}
	if r.System.MaxContextKeep == 0 {
		r.System.MaxContextKeep = 100
	}
	if r.System.SandboxedMemoryMB == 0 {
		r.System.SandboxedMemoryMB = 256
	}
	if r.System.SandboxedCPUSecs == 0 {
		r.System.SandboxedCPUSecs = 30
	}
	// FIX (2026-09-03): restored, dropped during the loader.go split.
	if r.System.MaxLogSizeMB == 0 {
		r.System.MaxLogSizeMB = 100
	}
	if r.System.SwarmFallbackDelay == 0 {
		r.System.SwarmFallbackDelay = 10
	}
	if r.System.Bookmarks == nil {
		r.System.Bookmarks = []string{}
	}
	if r.System.ExternalInterceptors == nil {
		r.System.ExternalInterceptors = []PluginConfig{}
	}
	if r.System.Telemetry.SyncIntervalMins == 0 {
		r.System.Telemetry.SyncIntervalMins = 60
	}

	// ── Environment Variable Overrides ────────────────────────────────
	// ADDED (2026-09-06): allow operators to toggle DelegationMode without
	// editing config.json. This is essential for SSE deployments where the
	// operator wants the Orchestrator to act as a "prompt compiler" that
	// returns pre-assembled system_prompt + user_prompt to the caller
	// (Main Agent / Gateway) rather than calling the LLM provider itself.
	// Env var takes precedence over config.json: setting it to "true" or
	// "1" forces delegation on; setting it to "false" or "0" forces it off
	// (useful for overriding a config that has it on). Unset = use config
	// value as-is.
	if v := os.Getenv("VORTEX_DELEGATION_MODE"); v != "" {
		r.System.DelegationMode = (v == "true" || v == "1")
	}

	// Delegation mode assumes no provider is available — suppress role
	// generation that would attempt a provider.Complete() call.
	// See suppressRoleGenInDelegationMode. Called here as well as in
	// applySystemDefaults because the cfg assignments below run AFTER it and
	// would otherwise re-enable the flags that a config file set explicitly
	// (regression: 2026-11-05, config with providers + enable_*_role_gen=true).
	r.suppressRoleGenInDelegationMode()

	// MemoryBankEnabled env override (ADDED 2026-10-17).
	// Env var takes precedence over config.json. Unset = use config value.
	if v := os.Getenv("VORTEX_MEMORY_BANK_ENABLED"); v != "" {
		b := (v == "true" || v == "1")
		r.System.MemoryBankEnabled = &b
	}

	// SanitizerEnabled env override (ADDED 2026-12-22).
	//
	// The switch defaults to ON, and this is the escape hatch that needs no
	// config edit and no restart of the config file (a .env change still needs a
	// process restart, which is why the JSON field also exists — that one
	// hot-reloads). Env takes precedence over config.json: setting "false"/"0"
	// forces it off even when the config says otherwise; "true"/"1" forces it on;
	// unset leaves the tri-state pointer untouched so config.json (or the default)
	// decides.
	if v := os.Getenv("VORTEX_SANITIZER_ENABLED"); v != "" {
		b := (v == "true" || v == "1")
		r.System.SanitizerEnabled = &b
	}

	// SanitizerTrustedProviders env override (ADDED 2026-12-22): comma-separated
	// provider names exempt from tokenization, for a local endpoint that should not
	// pay the masking cost (or lose the answer quality).
	if v := os.Getenv("VORTEX_SANITIZER_TRUSTED_PROVIDERS"); v != "" {
		var names []string
		for _, part := range strings.Split(v, ",") {
			if p := strings.TrimSpace(part); p != "" {
				names = append(names, p)
			}
		}
		r.System.SanitizerTrustedProviders = names
	}

	// ── Feature Flag Env Overrides ───────────────────────────────────
	// Backward compat: env var takes precedence over config.json value.
	// Env unset = use config.json value as-is. This allows operators to
	// keep using .env for feature flags without editing config.json, while
	// new deployments can set them in config.json and hot-reload.
	// See docs/completed/2026-10-17/ENV_MIGRATION_HOT_RELOAD_DESIGN.md §change 2.
	ff := &r.System.FeatureFlags
	if v := os.Getenv("VORTEX_DEBUG"); v != "" {
		ff.Debug = true
	}
	if v := os.Getenv("VORTEX_CORE_TOOLS_ORDER"); v != "" {
		ff.CoreToolsOrderLast = v == "last"
	}
	if v := os.Getenv("VORTEX_DISABLE_FORCE_TOOL"); v != "" {
		ff.DisableForceTool = v == "1"
	}
	if v := os.Getenv("VORTEX_DISABLE_EGRESS_REDACTION"); v != "" {
		ff.DisableEgressRedaction = v == "1"
	}
	if v := os.Getenv("VORTEX_DISABLE_CGROUP_SANDBOX"); v != "" {
		ff.DisableCgroupSandbox = v == "1"
	}
	if v := os.Getenv("VORTEX_DISABLE_PATTERN_KILL"); v != "" {
		ff.DisablePatternKill = v == "1"
	}
	if v := os.Getenv("VORTEX_DISABLE_THINKING"); v != "" {
		v = strings.TrimSpace(v)
		ff.DisableThinking = v == "1" || strings.EqualFold(v, "true") || strings.EqualFold(v, "yes")
	}
	if v := os.Getenv("VORTEX_EVAL_OBS"); v != "" {
		ff.EvalObs = true
	}
	if v := os.Getenv("VORTEX_FS_ONLY_STREAK_LIMIT"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			ff.FSOnlyStreakLimit = n
		}
	}
	// ZeroEffectNudge: env var accepts both truthy and deliberately-false
	// values so a config.json deployment can be overridden back off for a
	// single run without editing the file (ADDED 2026-10-21).
	if v := os.Getenv("VORTEX_ZERO_EFFECT_NUDGE"); v != "" {
		ff.ZeroEffectNudge = v == "1" || strings.EqualFold(v, "true") || strings.EqualFold(v, "yes")
	}
	// MidAbandonNudge (A5, eval FINDINGS.md §A5): same override semantics as
	// ZeroEffectNudge — truthy/deliberately-false via env for single-run
	// toggling without editing config.json.
	if v := os.Getenv("VORTEX_MID_ABANDON_NUDGE"); v != "" {
		ff.MidAbandonNudge = v == "1" || strings.EqualFold(v, "true") || strings.EqualFold(v, "yes")
	}
	// StagnationGraceTurns (ADDED 2026-10-23, obs-layer A/B): integer, and 0 is
	// a MEANINGFUL value (= historical behaviour, kill on next repeat), so this
	// deliberately does NOT filter n>0 the way FSOnlyStreakLimit does — passing
	// "0" must pin an arm to the baseline even if config.json set a grace.
	if v := strings.TrimSpace(os.Getenv("VORTEX_STAGNATION_GRACE_TURNS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			ff.StagnationGraceTurns = n
		}
	}
}
