package config

import "encoding/json"

// Plugin surface: the declarations shared by command guards, hooks, interceptors
// and external script providers — all of them run a developer-supplied script
// with a declared capability set and a content hash.
//
// Split out of types.go (file size ratchet). PluginPermissions is the security
// boundary for every one of these (network/filesystem/env/subprocess), so the
// types that consume it belong next to it.

// CommandGuardConfig declares an external command guard script that can
// block or allow commands before execution. Mode "deny" means the script
// acts as a blocklist (exit 0 = allow, non-zero = block); mode "allow"
// means it acts as an allowlist (exit 0 = allow, non-zero = block — same
// exit-code semantics, but timeout/exception defaults differ).
type CommandGuardConfig struct {
	Name      string `json:"name"`                 // human-readable identifier
	Script    string `json:"script"`               // path to guard script
	TimeoutMs int    `json:"timeout_ms,omitempty"` // 0 = 500ms default
	Mode      string `json:"mode,omitempty"`       // "deny" (default) | "allow"
}

// HookConfig declares a single automated hook. Point determines when it fires;
// Script is the path to a .lua/.py/.js/.sh script; Filter optionally restricts
// which tasks/steps/roles trigger the hook.
type HookConfig struct {
	Point       string            `json:"point"`                 // chat_habit|chat_pre_turn|chat_post_turn|step_pre|step_post|task_completion|decision_required
	Script      string            `json:"script"`                // path to hook script
	SHA256      string            `json:"sha256,omitempty"`      // content hash; empty = warn but allow (backward compat)
	Permissions PluginPermissions `json:"permissions,omitempty"` // capability declaration
	TimeoutMs   int               `json:"timeout_ms,omitempty"`  // 0 = 10s default
	Filter      HookFilter        `json:"filter,omitempty"`
}

// HookFilter restricts when a hook fires. All conditions must match (AND).
type HookFilter struct {
	RoleID       string `json:"role_id,omitempty"`       // exact match
	TaskContains string `json:"task_contains,omitempty"` // case-insensitive substring
	TaskType     string `json:"task_type,omitempty"`     // matched against role BaseCapability
	StepIDGlob   string `json:"step_id_glob,omitempty"`  // glob match on step ID
}

// PluginPermissions declares what a plugin script is allowed to access.
// Enforced at execution time via env filtering and sandbox configuration.
type PluginPermissions struct {
	Network    []string `json:"network,omitempty"`    // allowed domains; empty = no network
	Filesystem []string `json:"filesystem,omitempty"` // "read:path/" or "write:path/"; empty = no fs
	EnvVars    []string `json:"env_vars,omitempty"`   // allowed env var names; empty = none
	Subprocess bool     `json:"subprocess,omitempty"` // allow spawning child processes
}

// PluginConfig is the unified declaration for a developer-supplied plugin script.
// Used by ExternalInterceptor, HookRunner, and ExternalScriptProvider.
// Supports backward-compatible unmarshaling from a plain string (script path).
type PluginConfig struct {
	Script      string            `json:"script"`                // path to script file
	Lang        string            `json:"lang,omitempty"`        // python|node|lua|custom; auto-detected if empty
	SHA256      string            `json:"sha256,omitempty"`      // content hash; empty = warn but allow (backward compat)
	Permissions PluginPermissions `json:"permissions,omitempty"` // capability declaration
	TimeoutMs   int               `json:"timeout_ms,omitempty"`  // 0 = 10s default
}

// UnmarshalJSON allows PluginConfig to be specified as either a plain string
// (backward compat: just the script path) or a full object with hash/permissions.
func (p *PluginConfig) UnmarshalJSON(data []byte) error {
	// Try string first (backward compat: plain path)
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		p.Script = s
		return nil
	}
	// Fall back to full struct
	type alias PluginConfig
	var a alias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	*p = PluginConfig(a)
	return nil
}
