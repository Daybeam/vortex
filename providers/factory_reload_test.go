package providers

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/daybeam/vortex/config"
)

// TestReloadScriptProvider_UnwrapsRetryingProvider is a regression guard for W1:
// ReloadScriptProvider must find the *ScriptProvider inside the wrapper chain
// (RateLimitedProvider → RetryingProvider → ScriptProvider) that Get() installs.
// Before the unwrap fix, the type assertion p.(*ScriptProvider) always failed
// because cache stores *RetryingProvider, so reload was impossible.
func TestReloadScriptProvider_UnwrapsRetryingProvider(t *testing.T) {
	scriptPath := writeMinimalLuaScript(t)
	defer os.Remove(scriptPath)

	cfg := &config.ProviderConfig{
		Provider: "script",
		BaseURL:  "http://localhost:9999",
		Extra:    map[string]any{"script_path": scriptPath},
	}

	defer ClearCache()
	if _, err := Get(cfg, config.ExternalRuntimes{}); err != nil {
		t.Fatalf("Get() failed: %v", err)
	}

	listed := GetScriptProviders()
	if len(listed) == 0 {
		t.Fatal("GetScriptProviders() returned empty — unwrap is broken")
	}
	found := false
	for _, m := range listed {
		if m["script_path"] == scriptPath {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("script %q not found in GetScriptProviders() result: %v", scriptPath, listed)
	}

	if err := ReloadScriptProvider("test_script", cfg); err != nil {
		t.Fatalf("ReloadScriptProvider failed: %v", err)
	}
}

// TestReloadScriptProvider_NotFound verifies the error path when the provider
// is not in the cache.
func TestReloadScriptProvider_NotFound(t *testing.T) {
	defer ClearCache()
	cfg := &config.ProviderConfig{
		Provider: "script",
		BaseURL:  "http://localhost:9999",
	}
	err := ReloadScriptProvider("nonexistent", cfg)
	if err == nil {
		t.Fatal("expected error for nonexistent provider")
	}
}

// TestReloadScriptProvider_NotAScript verifies the error path when the cached
// provider is not a script provider.
func TestReloadScriptProvider_NotAScript(t *testing.T) {
	cfg := &config.ProviderConfig{
		Provider: "ollama",
		BaseURL:  "http://localhost:11434",
	}
	defer ClearCache()
	if _, err := Get(cfg, config.ExternalRuntimes{}); err != nil {
		t.Fatalf("Get() failed: %v", err)
	}
	err := ReloadScriptProvider("ollama_provider", cfg)
	if err == nil {
		t.Fatal("expected error for non-script provider")
	}
}

// Regression for F9/E8 (2026-11-29): distinct script providers shared one
// cache slot because providerCacheKey omitted extra.script_path, so the second
// role silently executed the first role's Lua script.
func TestGet_DistinctScriptProvidersKeepTheirOwnScript(t *testing.T) {
	defer ClearCache()
	dir := t.TempDir()
	firstPath := filepath.Join(dir, "first.lua")
	secondPath := filepath.Join(dir, "second.lua")
	for path, text := range map[string]string{firstPath: "FIRST", secondPath: "SECOND"} {
		script := `provider = { complete = function(req) return { text = "` + text + `" } end }`
		if err := os.WriteFile(path, []byte(script), 0644); err != nil {
			t.Fatal(err)
		}
	}

	firstCfg := &config.ProviderConfig{Provider: "script", Extra: map[string]any{"script_path": firstPath}}
	secondCfg := &config.ProviderConfig{Provider: "script", Extra: map[string]any{"script_path": secondPath}}
	first, err := Get(firstCfg, config.ExternalRuntimes{})
	if err != nil {
		t.Fatalf("Get(first) failed: %v", err)
	}
	second, err := Get(secondCfg, config.ExternalRuntimes{})
	if err != nil {
		t.Fatalf("Get(second) failed: %v", err)
	}

	for _, tc := range []struct {
		name string
		p    Provider
		want string
	}{
		{name: "first", p: first, want: "FIRST"},
		{name: "second", p: second, want: "SECOND"},
	} {
		resp, err := tc.p.Complete(context.Background(), CompleteRequest{User: "probe"})
		if err != nil {
			t.Fatalf("%s Complete failed: %v", tc.name, err)
		}
		if resp.Text != tc.want {
			t.Errorf("%s script returned %q, want %q", tc.name, resp.Text, tc.want)
		}
	}

	again, err := Get(firstCfg, config.ExternalRuntimes{})
	if err != nil {
		t.Fatalf("Get(first) again failed: %v", err)
	}
	if again != first {
		t.Fatal("identical script configs no longer share the cached provider")
	}
}

func TestProviderCacheKey_ScriptInstanceIdentity(t *testing.T) {
	base := config.ProviderConfig{Provider: "script", Extra: map[string]any{"script_path": "first.lua"}}
	otherScript := config.ProviderConfig{Provider: "script", Extra: map[string]any{"script_path": "second.lua"}}
	otherWorkspace := config.ProviderConfig{Provider: "script", Extra: map[string]any{"script_path": "first.lua", "workspace_root": "workspace-b"}}
	if providerCacheKey(&base) == providerCacheKey(&otherScript) {
		t.Fatal("different script paths share a cache key")
	}
	if providerCacheKey(&base) == providerCacheKey(&otherWorkspace) {
		t.Fatal("different script workspace roots share a cache key")
	}

	external := config.ProviderConfig{Provider: "external", Extra: map[string]any{"script_path": "first.py"}}
	otherExternal := config.ProviderConfig{Provider: "external", Extra: map[string]any{"script_path": "second.py"}}
	if providerCacheKey(&external) == providerCacheKey(&otherExternal) {
		t.Fatal("different external script paths share a cache key")
	}

	httpCfg := config.ProviderConfig{Provider: "custom", Protocol: "openai", BaseURL: "https://example.invalid"}
	scriptCfg := config.ProviderConfig{Provider: "custom", Protocol: "script", Extra: map[string]any{"script_path": "first.lua"}}
	if providerCacheKey(&httpCfg) == providerCacheKey(&scriptCfg) {
		t.Fatal("different effective protocols share a cache key")
	}
}

func writeMinimalLuaScript(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "test_provider.lua")
	content := `provider = {
  name = "test_script",
  complete = function(req)
    return { text = "hello from " .. req.user }
  end
}
`
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	return path
}
