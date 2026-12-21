package config

import (
	"time"

	"github.com/daybeam/vortex/pkg/filters"
)

// Skill declarations: how a skill is implemented, what it declares about its
// directory, and the path-only manifest of that directory.
//
// Split out of types.go (file size ratchet) so the skill surface — including
// the auth block, which is the piece the credential flow reads — sits in one
// file instead of being buried between provider and capability types.

type ExecutionMode string

const (
	ExecutionModeFlat      ExecutionMode = "flat"
	ExecutionModeDirectory ExecutionMode = "directory"
)

type SkillImplementation struct {
	SystemPrompt  string `json:"system_prompt"`
	PromptVersion string `json:"prompt_version"`
}

type Skill struct {
	ID              string                         `json:"id"`
	Name            string                         `json:"name"`
	Capability      string                         `json:"capability"`
	Domain          string                         `json:"domain,omitempty"`
	Description     string                         `json:"description"`
	InputSchema     map[string]any                 `json:"input_schema"`
	OutputSchema    map[string]any                 `json:"output_schema"`
	TokenEstimate   int                            `json:"token_estimate"`
	Requires        []string                       `json:"requires"`
	Incompatible    []string                       `json:"incompatible"`
	Source          SourceType                     `json:"source,omitempty"`
	Implementations map[string]SkillImplementation `json:"implementations"`

	// Extended fields for directory-based skills
	ExecutionMode ExecutionMode `json:"execution_mode,omitempty"`
	SkillDir      string        `json:"skill_dir,omitempty"`
	PromptsDir    string        `json:"prompts_dir,omitempty"`
	ToolsDir      string        `json:"tools_dir,omitempty"`

	// Multi-capability tags (symmetric with MCP.Provides).
	Provides []string `json:"provides,omitempty"`
	// MountPolicy gates skill granting by submitter tier (open/approval/
	// admin_only; default open — skills are prompt-level, see mount_policy.go).
	MountPolicy string `json:"mount_policy,omitempty"`
	// Directory content manifest — path list only, no file contents.
	Manifest *SkillManifest `json:"manifest,omitempty"`

	// Guardrails are read-only rules that skill evolution must not modify,
	// delete, or weaken. Injected into CrystallizeStepToSkill's additive-edit
	// prompt; verified via hash after generation. Skills with non-empty
	// Guardrails are exempt from PruneSkills. See SKILL_EVOLUTION_TRIAGE_GUARDRAILS_PLAN.md §2.
	Guardrails []string `json:"guardrails,omitempty"`

	// agentskills.io standard frontmatter fields (docs/completed/2026-10-26/AGENTIC_SKILL_EXPLORATION_DESIGN.md).
	// Parsed at import; surfaced as prompt hints at activation. Non-functional
	// for execution — compatibility warns, allowed-tools is advisory only.
	Compatibility string            `json:"compatibility,omitempty"`
	AllowedTools  []string          `json:"allowed_tools,omitempty"`
	License       string            `json:"license,omitempty"`
	Metadata      map[string]string `json:"metadata,omitempty"`

	// Auth declares how this skill's CLI obtains its login credential
	// (docs/plan/skill-cli-credential-design.md §6). Only the declaration is
	// carried here — never a credential value. The host renders the grant card
	// from it and writes pasted secrets through POST /api/credentials/{provider},
	// which is write-only.
	Auth *SkillAuth `json:"auth,omitempty"`

	// Trial marks a skill submitted from PendingSkills for one-shot instant use
	// (docs/completed/2026-10-24/TRIAL_SKILL_INSTANT_USE_DESIGN.md §4.1). Set by list_pending_skills
	// on the returned copy; never persisted by the registry (PendingSkills entries
	// themselves are not mutated — the flag travels with the session copy only).
	Trial bool `json:"trial,omitempty"`

	// StagedAt records when the skill was placed into PendingSkills (staging).
	// Used by PendingSkillGC to expire un-promoted external skills after TTL.
	// Zero value means the skill was not staged (native or already promoted).
	StagedAt time.Time `json:"staged_at,omitempty"`

	Filter filters.ToolFilter `json:"-"`
}

// SkillManifest is a path-only listing of a skill's directory contents.
// It stores relative paths (e.g. "references/xxx.md"), never file contents.
type SkillManifest struct {
	References []string `json:"references,omitempty"` // "references/xxx.md"
	Scripts    []string `json:"scripts,omitempty"`    // "scripts/xxx.sh"
	Assets     []string `json:"assets,omitempty"`     // "assets/xxx.png"
}
