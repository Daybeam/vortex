package core

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/daybeam/vortex/config"
)

// EventSkillIDCollision is logged when a skill definition with an existing ID
// but a different content digest arrives (promote_skill gate or the discovery
// syncer's direct-write branch). Same semantics as the loader's duplicate-ID
// warning: make the conflict visible. See P2 of
// docs/plan/SKILL_PROVENANCE_AND_SEP2640.md.
const EventSkillIDCollision = "EventSkillIDCollision"

// EventSkillReapprovalRequired is logged when an approved skill's content
// digest changed under the same ID: the skill is demoted from Skills back to
// PendingSkills staging so a human re-approves the new content (P3 of
// docs/plan/SKILL_PROVENANCE_AND_SEP2640.md).
const EventSkillReapprovalRequired = "EventSkillReapprovalRequired"

// SkillContentDigestVersion pins the canonical byte encoding hashed into
// config.Skill.ContentDigest. Bump the version when the framing changes so old
// digests are never mistaken for new ones.
const SkillContentDigestVersion = "skill-content-digest/v1"

// ComputeSkillContentDigest returns the SHA-256 hex digest of a skill's
// content-bearing bytes. Two definitions sharing an ID compare equal only when
// this digest matches — "approval binds content, not the name".
//
// Canonical input, v1 (NUL-separated fields):
//
//	version
//	"body" + body bytes, where body is:
//	    <SkillDir>/SKILL.md on disk when present (frontmatter + body), else
//	    skill.Description + newline + sorted "<lang>\n<prompt>" pairs from
//	    Implementations
//	"manifest" + sorted "<path>\t<sha256>" entries from Manifest.FileDigests
//	           (falling back to the sorted path list when digests are absent)
//
// Volatile fields are deliberately excluded: StagedAt, Source, SkillDir path,
// Trial.
func ComputeSkillContentDigest(skill *config.Skill) string {
	if skill == nil {
		return ""
	}
	h := sha256.New()
	write := func(s string) {
		h.Write([]byte(s))
		h.Write([]byte{0})
	}

	write(SkillContentDigestVersion)
	write("body")
	write(skillBodyForDigest(skill))

	write("manifest")
	if skill.Manifest != nil {
		if len(skill.Manifest.FileDigests) > 0 {
			paths := make([]string, 0, len(skill.Manifest.FileDigests))
			for p := range skill.Manifest.FileDigests {
				paths = append(paths, p)
			}
			sort.Strings(paths)
			for _, p := range paths {
				write(p + "\t" + skill.Manifest.FileDigests[p])
			}
		} else {
			paths := make([]string, 0, len(skill.Manifest.References)+len(skill.Manifest.Scripts)+len(skill.Manifest.Assets))
			paths = append(paths, skill.Manifest.References...)
			paths = append(paths, skill.Manifest.Scripts...)
			paths = append(paths, skill.Manifest.Assets...)
			sort.Strings(paths)
			for _, p := range paths {
				write(filepath.ToSlash(p))
			}
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// skillBodyForDigest returns the body bytes hashed by ComputeSkillContentDigest.
func skillBodyForDigest(skill *config.Skill) string {
	if skill.SkillDir != "" {
		if b, err := os.ReadFile(filepath.Join(skill.SkillDir, "SKILL.md")); err == nil {
			return string(b)
		}
	}
	if len(skill.Implementations) == 0 {
		return skill.Description
	}
	langs := make([]string, 0, len(skill.Implementations))
	for lang := range skill.Implementations {
		langs = append(langs, lang)
	}
	sort.Strings(langs)
	var b strings.Builder
	b.WriteString(skill.Description)
	b.WriteString("\n")
	for _, lang := range langs {
		fmt.Fprintf(&b, "%s\n%s\n", lang, skill.Implementations[lang].SystemPrompt)
	}
	return b.String()
}

// SkillDigest returns the recorded ContentDigest, computing it on the fly when
// absent (skills loaded from config/workspace, or persisted before P1 landed).
func SkillDigest(skill *config.Skill) string {
	if skill == nil {
		return ""
	}
	if skill.ContentDigest != "" {
		return skill.ContentDigest
	}
	return ComputeSkillContentDigest(skill)
}

// shortDigest trims a digest for human-facing messages (full hex is noisy).
func shortDigest(d string) string {
	if len(d) > 12 {
		return d[:12]
	}
	return d
}
