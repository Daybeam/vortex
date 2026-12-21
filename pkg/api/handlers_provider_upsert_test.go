package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/daybeam/vortex/config"
)

// Q-21: update-provider is an upsert. Create if absent, overlay if present,
// without ever letting a redaction sentinel or a blank field destroy a key.
func TestUpdateProviderHandler_Upsert(t *testing.T) {
	app, tmpDir := setupTestApp(t)
	defer os.RemoveAll(tmpDir)
	handler := NewAPIHandler(app)

	post := func(body map[string]any) (int, map[string]any) {
		t.Helper()
		raw, _ := json.Marshal(body)
		req, _ := http.NewRequest("POST", "/api/config/update-provider", bytes.NewBuffer(raw))
		rr := httptest.NewRecorder()
		handler.UpdateProviderHandler(rr, req)
		var out map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &out)
		return rr.Code, out
	}

	// 1. Create.
	code, out := post(map[string]any{
		"name": "mini", "provider": "openai", "model": "gpt-4o-mini",
		"api_key": "sk-live-1", "base_url": "https://api.example.com",
	})
	if code != http.StatusOK || out["created"] != true {
		t.Fatalf("create: code=%d out=%v", code, out)
	}
	app.Registry.Mu.RLock()
	got := app.Registry.Providers["mini"]
	app.Registry.Mu.RUnlock()
	if got == nil || got.Model != "gpt-4o-mini" || got.APIKey != "sk-live-1" || got.BaseURL != "https://api.example.com" {
		t.Fatalf("created provider = %+v", got)
	}

	// 2. Overwrite one field: the rest must survive, and a blank api_key must
	// not wipe the stored key.
	code, out = post(map[string]any{
		"name": "mini", "provider": "openai", "model": "gpt-4.1", "api_key": "",
	})
	if code != http.StatusOK || out["created"] != false {
		t.Fatalf("update: code=%d out=%v", code, out)
	}
	app.Registry.Mu.RLock()
	got = app.Registry.Providers["mini"]
	app.Registry.Mu.RUnlock()
	if got.Model != "gpt-4.1" {
		t.Errorf("model = %q, want gpt-4.1", got.Model)
	}
	if got.APIKey != "sk-live-1" {
		t.Errorf("api_key = %q, a blank submit must keep the stored key", got.APIKey)
	}
	if got.BaseURL != "https://api.example.com" {
		t.Errorf("base_url = %q, an unsubmitted field must survive", got.BaseURL)
	}

	// 3. A GET→POST round-trip carries the mask; that must also keep the key.
	code, _ = post(map[string]any{
		"name": "mini", "provider": "openai", "model": "gpt-4.1", "api_key": config.RedactedSecret,
	})
	if code != http.StatusOK {
		t.Fatalf("mask round-trip: code=%d", code)
	}
	app.Registry.Mu.RLock()
	got = app.Registry.Providers["mini"]
	app.Registry.Mu.RUnlock()
	if got.APIKey != "sk-live-1" {
		t.Errorf("api_key = %q, the redaction sentinel must never be persisted", got.APIKey)
	}

	// 4. The sentinel on a NEW provider is a caller bug: refuse it.
	code, _ = post(map[string]any{
		"name": "ghost", "provider": "openai", "model": "x", "api_key": config.RedactedSecret,
	})
	if code != http.StatusBadRequest {
		t.Fatalf("sentinel on create: code=%d, want 400", code)
	}
	app.Registry.Mu.RLock()
	_, exists := app.Registry.Providers["ghost"]
	app.Registry.Mu.RUnlock()
	if exists {
		t.Error("a rejected provider must not be created")
	}

	// 5. Names become patch paths, so separators are refused.
	for _, bad := range []string{"a/b", "a~b", "", "  ", string(make([]byte, 65))} {
		code, _ := post(map[string]any{"name": bad, "provider": "openai", "model": "x"})
		if code != http.StatusBadRequest {
			t.Errorf("name %q: code=%d, want 400", bad, code)
		}
	}

	// 6. Non-POST is 405.
	req, _ := http.NewRequest("GET", "/api/config/update-provider", nil)
	rr := httptest.NewRecorder()
	handler.UpdateProviderHandler(rr, req)
	if rr.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET status = %d, want 405", rr.Code)
	}
}
