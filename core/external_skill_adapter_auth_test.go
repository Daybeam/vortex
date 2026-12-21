package core

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/daybeam/vortex/config"
)

const authSkillMD = `---
name: ima-cli
description: IMA CLI helper
allowed-tools: Read Bash
auth:
  mode: credential_paste
  provider: ima
  login_url: "https://ima.example.com/login"
  fields:
    - key: api_key
      label: API Key
      secret: true
  store:
    type: file
    path: ~/.config/ima/{key}
    mode: "0600"
  probe:
    cmd: ima auth status
    expect_exit: 0
  verify:
    cmd: ima whoami
---

# IMA CLI

Run ` + "`ima`" + ` with the stored key.
`

func writeAuthSkill(t *testing.T, name, content string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestParseExternalSkillFile_AuthBlock(t *testing.T) {
	dir := writeAuthSkill(t, "ima-cli", authSkillMD)
	meta, err := parseExternalSkillFile(filepath.Join(dir, "SKILL.md"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if meta.Name != "ima-cli" {
		t.Errorf("name = %q", meta.Name)
	}
	if len(meta.AllowedTools) != 2 {
		t.Errorf("allowed-tools = %v", meta.AllowedTools)
	}
	a := meta.Auth
	if a == nil {
		t.Fatal("auth block was not parsed")
	}
	if a.Mode != config.SkillAuthModeCredentialPaste || a.Provider != "ima" {
		t.Errorf("mode/provider = %q/%q", a.Mode, a.Provider)
	}
	if a.LoginURL != "https://ima.example.com/login" {
		t.Errorf("login_url = %q", a.LoginURL)
	}
	if len(a.Fields) != 1 || a.Fields[0].Key != "api_key" || a.Fields[0].Label != "API Key" || !a.Fields[0].Secret {
		t.Errorf("fields = %+v", a.Fields)
	}
	if a.Store == nil || a.Store.Type != "file" || a.Store.Path != "~/.config/ima/{key}" || a.Store.Mode != "0600" {
		t.Errorf("store = %+v", a.Store)
	}
	if a.Probe == nil || a.Probe.Cmd != "ima auth status" || a.Probe.ExpectExit != 0 {
		t.Errorf("probe = %+v", a.Probe)
	}
	if a.Verify == nil || a.Verify.Cmd != "ima whoami" {
		t.Errorf("verify = %+v", a.Verify)
	}
	if meta.Body == "" || containsLine(meta.Body, "mode: credential_paste") {
		t.Errorf("auth lines leaked into body: %q", meta.Body)
	}
}

func containsLine(body, want string) bool {
	for _, line := range strings.Split(body, "\n") {
		if line == want {
			return true
		}
	}
	return false
}

func TestParseExternalSkillFile_NoAuthBlock(t *testing.T) {
	content := "---\nname: plain\ndescription: no auth here\nmode: credential_paste\n---\n# body\n"
	dir := writeAuthSkill(t, "plain", content)
	meta, err := parseExternalSkillFile(filepath.Join(dir, "SKILL.md"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if meta.Auth != nil {
		t.Errorf("top-level mode: must not create an auth block, got %+v", meta.Auth)
	}
}

func TestParseExternalSkillFile_AuthBlockInlineField(t *testing.T) {
	content := "---\nname: inline\n" +
		"auth:\n  mode: credential_paste\n  fields:\n    - key: token\n  store:\n    type: file\n    path: ~/.config/inline/{key}\n---\n"
	dir := writeAuthSkill(t, "inline", content)
	meta, err := parseExternalSkillFile(filepath.Join(dir, "SKILL.md"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if meta.Auth == nil || len(meta.Auth.Fields) != 1 || meta.Auth.Fields[0].Key != "token" {
		t.Fatalf("inline field not parsed: %+v", meta.Auth)
	}
	if meta.Auth.Fields[0].Secret {
		t.Errorf("secret must only be set when declared")
	}
}

// TestLocalDirSource_AuthReachesCredentialProvider pins the whole chain:
// SKILL.md frontmatter -> Discover -> config.Skill -> registry endpoint target.
func TestLocalDirSource_AuthReachesCredentialProvider(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "ima-cli")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(authSkillMD), 0o644); err != nil {
		t.Fatal(err)
	}

	src := NewLocalDirSource("test-local", DiscoveryKindSkill, root, true)
	items, err := src.Discover(t.Context())
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	if len(items) != 1 || items[0].Auth == nil {
		t.Fatalf("auth not carried on DiscoveredItem: %+v", items)
	}

	skill := discoveredItemToSkillWithDir(items[0], dir)
	if skill.Auth == nil || skill.Auth.Mode != config.SkillAuthModeCredentialPaste {
		t.Fatalf("auth lost in ingestion: %+v", skill.Auth)
	}

	reg := &config.Registry{Skills: map[string]*config.Skill{skill.ID: skill}}
	cp, err := reg.CredentialProvider("ima")
	if err != nil {
		t.Fatalf("CredentialProvider: %v", err)
	}
	if cp.Dir != "~/.config/ima" || cp.Files["api_key"] != "api_key" || cp.Mode != 0o600 {
		t.Errorf("write target = %+v", cp)
	}
}
