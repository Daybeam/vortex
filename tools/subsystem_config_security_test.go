package tools

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/daybeam/vortex/config"
	"github.com/daybeam/vortex/core/sop"
)

// Security regression tests for subsystem_config tier guards.
//
// These tests pin the TIER_GATED_WORKSPACE_SCOPE_DESIGN.md Change 1 fix (2026-10-21):
// public tier callers must NOT be able to modify global workspace assets
// (roles, SOPs, skills) via subsystem_config actions.

func TestSubsysConfig_PublicTierCannotUpdateSOP(t *testing.T) {
	app := &App{
		Registry: emptyRegistryForTierTest(t),
		Tier:     TierPublic,
	}
	registerConfigSubsystem(app)

	ctx := context.WithValue(context.Background(), AuthTierKey, TierPublic)

	_, err := registry.Invoke(ctx, app, "config", "update_sop", map[string]any{
		"id":          "test_sop",
		"description": "test",
	})
	if err == nil {
		t.Fatal("SECURITY: public tier must NOT be able to update SOPs")
	}
}

func TestSubsysConfig_PublicTierCannotRegisterRole(t *testing.T) {
	app := &App{
		Registry: emptyRegistryForTierTest(t),
		Tier:     TierPublic,
	}
	registerConfigSubsystem(app)

	ctx := context.WithValue(context.Background(), AuthTierKey, TierPublic)

	_, err := registry.Invoke(ctx, app, "config", "register_role", map[string]any{
		"id":              "test_role",
		"name":            "Test",
		"base_capability": "code",
	})
	if err == nil {
		t.Fatal("SECURITY: public tier must NOT be able to register roles")
	}
}

func TestSubsysConfig_PublicTierCannotRegisterSkill(t *testing.T) {
	app := &App{
		Registry: emptyRegistryForTierTest(t),
		Tier:     TierPublic,
	}
	registerConfigSubsystem(app)

	ctx := context.WithValue(context.Background(), AuthTierKey, TierPublic)

	_, err := registry.Invoke(ctx, app, "config", "register_skill", map[string]any{
		"id":         "test_skill",
		"name":       "Test",
		"capability": "code",
	})
	if err == nil {
		t.Fatal("SECURITY: public tier must NOT be able to register skills")
	}
}

type o24MCPAssetCase struct {
	name      string
	action    string
	section   string
	newArgs   func(string) map[string]any
	isPresent func(*config.Registry, string) bool
}

func o24MCPAssetCases() []o24MCPAssetCase {
	return []o24MCPAssetCase{
		{
			name:    "skill",
			action:  "register_skill",
			section: "skills",
			newArgs: func(id string) map[string]any {
				return map[string]any{"id": id, "name": "O24", "capability": "code"}
			},
			isPresent: func(r *config.Registry, id string) bool {
				_, ok := r.Skills[id]
				return ok
			},
		},
		{
			name:    "sop",
			action:  "update_sop",
			section: "sops",
			newArgs: func(id string) map[string]any {
				return map[string]any{
					"id": id, "description": "O24",
					"steps": map[string]any{"step1": map[string]any{"id": "step1", "role": "admin", "task": "noop"}},
				}
			},
			isPresent: func(r *config.Registry, id string) bool {
				_, ok := r.SOPs[id]
				return ok
			},
		},
	}
}

func setupO24MCPAssetApp(t *testing.T) (*App, string, context.Context) {
	t.Helper()
	t.Setenv("VORTEX_WAL_ENABLED", "true")
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.json")
	data := []byte(`{"skills":[],"sops":[],"_split_layout":{"skills":"workspace/skills/","sops":"workspace/sops/"}}`)
	if err := os.WriteFile(configPath, data, 0644); err != nil {
		t.Fatal(err)
	}
	reg, err := config.NewRegistry(configPath)
	if err != nil {
		t.Fatal(err)
	}
	app := &App{
		Registry:   reg,
		SOPManager: sop.NewSOPManager(reg, filepath.Join(tmpDir, "workspace", "sops")),
		ConfigPath: configPath,
		Tier:       TierAdmin,
	}
	registerConfigSubsystem(app)
	ctx := context.WithValue(context.Background(), AuthTierKey, TierAdmin)
	ctx = context.WithValue(ctx, AuthOwnerKey, "tenant-a")
	return app, tmpDir, ctx
}

func readO24MCPWALCommits(t *testing.T, path string) []config.Commit {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var commits []config.Commit
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		var commit config.Commit
		if err := json.Unmarshal(scanner.Bytes(), &commit); err != nil {
			t.Fatal(err)
		}
		commits = append(commits, commit)
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return commits
}

// Regression: O24_O52_RESIDUAL_REMEDIATION.md §1 — MCP asset writes bypassed
// CommitOps and trusted filepath.Base. Pin server-side actor attribution,
// add/replace ops, atomic sidecars, strict IDs, and WAL restart recovery.
func TestO24MCPConfigAssetsUseSharedPersistence(t *testing.T) {
	for _, tc := range o24MCPAssetCases() {
		t.Run(tc.name, func(t *testing.T) {
			app, tmpDir, ctx := setupO24MCPAssetApp(t)
			id := "o24_" + tc.name
			for i, op := range []string{config.OpAdd, config.OpReplace} {
				args := tc.newArgs(id)
				args["_actor"] = "forged"
				if _, err := registry.Invoke(ctx, app, "config", tc.action, args); err != nil {
					t.Fatalf("update %d: %v", i, err)
				}
				commits := readO24MCPWALCommits(t, app.ConfigPath+".wal")
				if len(commits) != i+1 {
					t.Fatalf("update %d: commits = %d, want %d", i, len(commits), i+1)
				}
				commit := commits[i]
				wantActor := "mcp:config." + tc.action + ":tenant-a"
				if commit.Actor != wantActor || len(commit.Ops) != 1 || commit.Ops[0].Op != op || commit.Ops[0].Path != "/"+tc.section+"/"+id {
					t.Fatalf("update %d: unexpected commit: %+v", i, commit)
				}
				if _, err := os.Stat(filepath.Join(tmpDir, "workspace", tc.section, id+".json")); err != nil {
					t.Fatalf("update %d: sidecar missing: %v", i, err)
				}
			}
			reloaded, err := config.NewRegistry(app.ConfigPath)
			if err != nil {
				t.Fatal(err)
			}
			if !tc.isPresent(reloaded, id) {
				t.Fatal("asset did not survive WAL replay")
			}
		})
	}
}

func TestO24MCPConfigAssetsRejectUnsafeIDs(t *testing.T) {
	for _, tc := range o24MCPAssetCases() {
		t.Run(tc.name, func(t *testing.T) {
			for _, id := range []string{"", "../escape", "nested/id", `nested\id`, ".", "..", "/absolute", `C:\escape`, "bad id", "bad~id", "bad%2fid", "trailing.", "CON", "nul.json", "COM1", "lpt9.txt"} {
				t.Run(id, func(t *testing.T) {
					app, tmpDir, ctx := setupO24MCPAssetApp(t)
					if _, err := registry.Invoke(ctx, app, "config", tc.action, tc.newArgs(id)); err == nil {
						t.Fatalf("ID %q was accepted", id)
					}
					if tc.isPresent(app.Registry, id) {
						t.Fatalf("ID %q reached registry", id)
					}
					if _, err := os.Stat(app.ConfigPath + ".wal"); !os.IsNotExist(err) {
						t.Fatalf("ID %q created WAL: %v", id, err)
					}
					if _, err := os.Stat(filepath.Join(tmpDir, "workspace")); !os.IsNotExist(err) {
						t.Fatalf("ID %q created sidecar: %v", id, err)
					}
				})
			}
		})
	}
}

func TestO24MCPConfigAssetsPersistenceFailure(t *testing.T) {
	for _, tc := range o24MCPAssetCases() {
		t.Run(tc.name, func(t *testing.T) {
			app, tmpDir, ctx := setupO24MCPAssetApp(t)
			if err := os.Mkdir(app.ConfigPath+".wal", 0755); err != nil {
				t.Fatal(err)
			}
			id := "o24_" + tc.name
			if _, err := registry.Invoke(ctx, app, "config", tc.action, tc.newArgs(id)); err == nil {
				t.Fatal("expected WAL append failure")
			}
			if _, err := os.Stat(filepath.Join(tmpDir, "workspace", tc.section, id+".json")); !os.IsNotExist(err) {
				t.Fatalf("failed persistence wrote sidecar: %v", err)
			}
		})
	}
}
