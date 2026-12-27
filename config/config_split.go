package config

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/daybeam/vortex/schemas"
)

const (
	defaultSplitThresholdBytes = 100 * 1024 // Split whole file if > 100KB
	itemSplitThresholdBytes    = 20 * 1024  // Split individual item to its own file if > 20KB
	countSplitThreshold        = 20         // Split section to directory if > 20 items
)

type SplitLayout struct {
	Version    int    `json:"version"`
	MCPs       string `json:"mcps,omitempty"`
	Roles      string `json:"roles,omitempty"`
	RoleGroups string `json:"role_groups,omitempty"`
	Skills     string `json:"skills,omitempty"` // ADDED (2026-08-16)
	SOPs       string `json:"sops,omitempty"`   // ADDED (2026-08-31)
}

func splitThresholdBytes() int {
	if v := os.Getenv("VORTEX_CONFIG_SPLIT_THRESHOLD"); v != "" {
		var n int
		if _, err := fmt.Sscanf(v, "%d", &n); err == nil && n > 0 {
			return n
		}
	}
	return defaultSplitThresholdBytes
}

func autoSplitDisabled() bool {
	return os.Getenv("VORTEX_CONFIG_NO_AUTOSPLIT") == "1"
}
func (r *Registry) getSplitLayout() *SplitLayout {
	r.splitLayoutMu.RLock()
	defer r.splitLayoutMu.RUnlock()
	return r.splitLayout
}

func (r *Registry) setSplitLayout(sl *SplitLayout) {
	r.splitLayoutMu.Lock()
	defer r.splitLayoutMu.Unlock()
	r.splitLayout = sl
}
func loadSplitFiles(configPath string, sl *SplitLayout, cfg *Config) {
	if sl == nil {
		return
	}
	dir := ConfigDir(configPath)

	loadSection(filepath.Join(dir, sl.MCPs), &cfg.MCPs)
	loadSection(filepath.Join(dir, sl.Roles), &cfg.Roles)
	loadSection(filepath.Join(dir, sl.RoleGroups), &cfg.RoleGroups)
	// V4 restart path (REAL_MODEL_VERIFICATION_MATRIX §7.2): writeSplit has
	// always written sl.Skills, but the read side never loaded it. That only
	// worked by coincidence when sl.Skills was the default workspace/skills/,
	// which loadSkillsLocked scans separately; any other split skills dir lost
	// every skill (and its content_digest/approved_digest) on restart.
	loadSection(filepath.Join(dir, sl.Skills), &cfg.Skills)
	loadSection(filepath.Join(dir, sl.SOPs), &cfg.SOPs)
}

func loadSection[T any](path string, target *[]T) {
	if path == "" || strings.HasSuffix(path, string(filepath.Separator)) || strings.HasSuffix(path, "/") {
		// If it's a directory (or intended to be), we'll handle it below.
		// Actually, filepath.Join with empty string doesn't help much.
	}

	// Check if path exists
	info, err := os.Stat(path)
	if err != nil {
		return
	}

	if info.IsDir() {
		// Load all .json files from directory
		files, err := os.ReadDir(path)
		if err != nil {
			log.Printf("warning: failed to read split config directory %s: %v", path, err)
			return
		}
		for _, f := range files {
			if !f.IsDir() && strings.HasSuffix(strings.ToLower(f.Name()), ".json") {
				var item T
				data, err := os.ReadFile(filepath.Join(path, f.Name()))
				if err != nil {
					continue
				}
				if err := json.Unmarshal(data, &item); err == nil {
					*target = append(*target, item)
				}
			}
		}
	} else {
		// Load from single file
		data, err := os.ReadFile(path)
		if err != nil {
			return
		}
		var items []T
		if err := json.Unmarshal(data, &items); err == nil {
			*target = append(*target, items...)
		} else {
			// Maybe it's a single item in a split file?
			// (Though usually split files are arrays)
			var item T
			if err := json.Unmarshal(data, &item); err == nil {
				*target = append(*target, item)
			} else {
				log.Printf("warning: failed to parse split config file %s: %v", path, err)
			}
		}
	}
}
func (r *Registry) persistSplitOrWhole(cfg Config) error {
	existing := r.getSplitLayout()

	whole, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}

	if existing != nil {
		return r.writeSplit(cfg, existing)
	}

	if autoSplitDisabled() || len(whole) <= splitThresholdBytes() {
		return atomicWriteFile(r.configPath, whole, 0644)
	}

	// Default split layout for new migrations
	sl := &SplitLayout{
		Version:    2,
		MCPs:       "workspace/mcps/",
		Roles:      "workspace/roles/",
		RoleGroups: "workspace/role_groups/",
		Skills:     "workspace/skills/",
		SOPs:       "workspace/sops/",
	}
	return r.writeSplit(cfg, sl)
}

func (r *Registry) writeSplit(cfg Config, sl *SplitLayout) error {
	dir := ConfigDir(r.configPath)

	if err := writeSection(dir, sl.MCPs, cfg.MCPs, func(m MCPDef) string { return m.ID }); err != nil {
		return err
	}
	if err := writeSection(dir, sl.Roles, cfg.Roles, func(role Role) string { return role.ID }); err != nil {
		return err
	}
	if err := writeSection(dir, sl.RoleGroups, cfg.RoleGroups, func(g RoleGroup) string { return g.ID }); err != nil {
		return err
	}
	if err := writeSection(dir, sl.Skills, cfg.Skills, func(s Skill) string { return s.ID }); err != nil {
		return err
	}
	if err := writeSection(dir, sl.SOPs, cfg.SOPs, func(s schemas.SOP) string { return s.ID }); err != nil {
		return err
	}

	mainCfg := cfg
	mainCfg.SplitLayout = sl
	mainCfg.MCPs = nil
	mainCfg.Roles = nil
	mainCfg.RoleGroups = nil
	mainCfg.Skills = nil
	mainCfg.SOPs = nil

	mainData, err := json.MarshalIndent(mainCfg, "", "  ")
	if err != nil {
		return err
	}
	if err := atomicWriteFile(r.configPath, mainData, 0644); err != nil {
		return fmt.Errorf("writing main config file: %w", err)
	}

	r.setSplitLayout(sl)
	return nil
}

func writeSection[T any](baseDir, sectionPath string, items []T, getID func(T) string) error {
	if sectionPath == "" {
		return nil
	}

	fullPath := filepath.Join(baseDir, sectionPath)
	isDir := strings.HasSuffix(sectionPath, "/") || strings.HasSuffix(sectionPath, string(filepath.Separator))

	if !isDir && (len(items) > countSplitThreshold) {
		// Auto-promote to directory if it's getting too big
		isDir = true
		sectionPath = sectionPath + "/" // Ensure it ends with / for future loads if needed
		fullPath = filepath.Join(baseDir, sectionPath)
	}

	if isDir {
		if err := os.MkdirAll(fullPath, 0755); err != nil {
			return fmt.Errorf("creating directory %s: %w", fullPath, err)
		}

		// Collect current IDs for pruning
		currentIDs := make(map[string]bool, len(items))

		// Write each item to its own file
		for _, item := range items {
			id := getID(item)
			if id == "" {
				continue
			}
			currentIDs[id] = true
			data, err := json.MarshalIndent(item, "", "  ")
			if err != nil {
				return err
			}
			itemPath := filepath.Join(fullPath, id+".json")
			if err := atomicWriteFile(itemPath, data, 0644); err != nil {
				return fmt.Errorf("writing item %s to %s: %w", id, itemPath, err)
			}
		}

		// FIX (2026-08-08): Prune orphaned files. If an item was unregistered,
		// its file remains in the split-layout directory. Clean it up so it
		// doesn't resurface on the next reload/restart. This also handles the
		// case where len(items) == 0 (formerly an early return bug).
		files, err := os.ReadDir(fullPath)
		if err == nil {
			for _, f := range files {
				if f.IsDir() || !strings.HasSuffix(f.Name(), ".json") {
					continue
				}
				id := strings.TrimSuffix(f.Name(), ".json")
				if !currentIDs[id] {
					_ = os.Remove(filepath.Join(fullPath, f.Name()))
				}
			}
		}
	} else {
		// Write all items to single file
		data, err := json.MarshalIndent(items, "", "  ")
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(fullPath), 0755); err != nil {
			return err
		}
		if err := atomicWriteFile(fullPath, data, 0644); err != nil {
			return fmt.Errorf("writing section to %s: %w", fullPath, err)
		}
	}
	return nil
}

// ValidateAssetID accepts one portable filename and JSON Pointer component.
// filepath.Base is not validation: it accepts traversal and leaves the registry
// key different from the sidecar filename.
func ValidateAssetID(id string) error {
	if id == "" {
		return fmt.Errorf("ID is required")
	}
	if id[len(id)-1] == '.' {
		return fmt.Errorf("ID %q must not end with '.'", id)
	}
	stem := strings.ToUpper(strings.SplitN(id, ".", 2)[0])
	if stem == "CON" || stem == "PRN" || stem == "AUX" || stem == "NUL" ||
		len(stem) == 4 && (strings.HasPrefix(stem, "COM") || strings.HasPrefix(stem, "LPT")) && stem[3] >= '1' && stem[3] <= '9' {
		return fmt.Errorf("ID %q is a reserved Windows device name", id)
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		isAlphaNum := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
		if isAlphaNum || c == '_' || c == '-' || (i > 0 && c == '.') {
			continue
		}
		return fmt.Errorf("ID %q must be a single component using letters, digits, '_', '-' or '.'", id)
	}
	return nil
}

// CommitWorkspaceAsset applies a registry patch and then atomically writes its
// runtime sidecar. The two writes are not transactional: CommitOps does not roll
// back memory when WAL append fails, and a later sidecar failure is returned.
func (r *Registry) CommitWorkspaceAsset(section, id string, value any, sidecarDir, actor, taskID string) error {
	if section != "skills" && section != "sops" {
		return fmt.Errorf("unsupported workspace asset section %q", section)
	}
	if err := ValidateAssetID(id); err != nil {
		return err
	}
	data, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("marshal %s asset %q: %w", section, id, err)
	}

	r.Mu.RLock()
	exists := r.assetExistsLocked(section, id)
	r.Mu.RUnlock()
	op := OpAdd
	if exists {
		op = OpReplace
	}
	if err := r.CommitOps([]PatchOp{{Op: op, Path: "/" + section + "/" + id, Value: data}}, actor, taskID); err != nil {
		return err
	}

	sidecar, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal %s sidecar %q: %w", section, id, err)
	}
	if sidecarDir == "" {
		sidecarDir = filepath.Join(ConfigDir(r.GetConfigPath()), "workspace", section)
	}
	if err := os.MkdirAll(sidecarDir, 0755); err != nil {
		return fmt.Errorf("create %s directory: %w", section, err)
	}
	if err := WriteConfigFileAtomic(filepath.Join(sidecarDir, id+".json"), sidecar, 0644); err != nil {
		return fmt.Errorf("write %s sidecar: %w", section, err)
	}
	return nil
}

func (r *Registry) assetExistsLocked(section, id string) bool {
	if section == "skills" {
		_, ok := r.Skills[id]
		return ok
	}
	_, ok := r.SOPs[id]
	return ok
}

// WriteConfigFileAtomic exposes the registry's temp-file-and-rename writer for
// runtime asset sidecars. Callers must validate the path/ID before writing; this
// only guarantees replacement is atomic, not that a multi-file update is a
// transaction. Registry configuration changes still go through CommitOps.
func WriteConfigFileAtomic(path string, data []byte, perm os.FileMode) error {
	return atomicWriteFile(path, data, perm)
}

func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if dir == "" {
		dir = "."
	}
	tmp, err := os.CreateTemp(dir, ".cfgtmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	_, werr := tmp.Write(data)
	cerr := tmp.Close()
	if werr != nil {
		os.Remove(tmpPath)
		return werr
	}
	if cerr != nil {
		os.Remove(tmpPath)
		return cerr
	}
	// audit fix L5: surface Chmod failure — previously swallowed, so the file
	// was renamed with whatever permissions the temp file happened to have
	// (potentially too permissive for config files that may contain secrets).
	if err := os.Chmod(tmpPath, perm); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("atomic write %s: chmod failed: %w", path, err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		if _, statErr := os.Stat(path); statErr == nil {
			if remErr := os.Remove(path); remErr == nil {
				if err2 := os.Rename(tmpPath, path); err2 == nil {
					return nil
				}
			}
		}
		os.Remove(tmpPath)
		return fmt.Errorf("atomic write %s: %w", path, err)
	}
	return nil
}
