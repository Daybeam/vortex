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

// AG-4: the nav layout is agent-writable config, validated against a closed
// component vocabulary before it is persisted.
func TestUpdateLayoutHandler(t *testing.T) {
	app, tmpDir := setupTestApp(t)
	defer os.RemoveAll(tmpDir)
	handler := NewAPIHandler(app)

	body, _ := json.Marshal(config.Layout{Pages: []config.LayoutPage{
		{ID: "chat", Component: config.LayoutComponentChat, Enabled: true, Order: 0},
		{ID: "telemetry", Component: config.LayoutComponentObservability, Label: "Telemetry", Enabled: true, Order: 1},
	}})
	req, _ := http.NewRequest("POST", "/api/config/update-layout", bytes.NewBuffer(body))
	rr := httptest.NewRecorder()
	handler.UpdateLayoutHandler(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}

	app.Registry.Mu.RLock()
	got := app.Registry.Layout
	app.Registry.Mu.RUnlock()
	if got == nil || len(got.Pages) != 2 || got.Pages[1].Label != "Telemetry" {
		t.Fatalf("persisted layout = %+v", got)
	}

	// GET /api/config exposes the same layout under "layout".
	req, _ = http.NewRequest("GET", "/api/config", nil)
	rr = httptest.NewRecorder()
	handler.ConfigHandler(rr, req)
	var cfg struct {
		Layout *config.Layout `json:"layout"`
	}
	if err := json.NewDecoder(rr.Body).Decode(&cfg); err != nil {
		t.Fatalf("decode config: %v", err)
	}
	if cfg.Layout == nil || len(cfg.Layout.Pages) != 2 {
		t.Fatalf("config layout = %+v", cfg.Layout)
	}
}

func TestUpdateLayoutHandler_Rejects(t *testing.T) {
	app, tmpDir := setupTestApp(t)
	defer os.RemoveAll(tmpDir)
	handler := NewAPIHandler(app)

	cases := map[string]string{
		"unknown component": `{"pages":[{"id":"x","component":"custom_dashboard","enabled":true}]}`,
		"empty pages":       `{"pages":[]}`,
		"all disabled":      `{"pages":[{"id":"chat","component":"chat","enabled":false}]}`,
		"duplicate id":      `{"pages":[{"id":"a","component":"chat","enabled":true},{"id":"a","component":"replay","enabled":true}]}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			req, _ := http.NewRequest("POST", "/api/config/update-layout", bytes.NewBufferString(body))
			rr := httptest.NewRecorder()
			handler.UpdateLayoutHandler(rr, req)
			if rr.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (body %s)", rr.Code, body)
			}
			app.Registry.Mu.RLock()
			persisted := app.Registry.Layout
			app.Registry.Mu.RUnlock()
			if persisted != nil {
				t.Fatalf("a rejected layout must not be persisted: %+v", persisted)
			}
		})
	}

	// Non-POST is 405.
	req, _ := http.NewRequest("GET", "/api/config/update-layout", nil)
	rr := httptest.NewRecorder()
	handler.UpdateLayoutHandler(rr, req)
	if rr.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET status = %d, want 405", rr.Code)
	}
}

func TestConfigHandler_DefaultLayout(t *testing.T) {
	app, tmpDir := setupTestApp(t)
	defer os.RemoveAll(tmpDir)
	handler := NewAPIHandler(app)

	req, _ := http.NewRequest("GET", "/api/config", nil)
	rr := httptest.NewRecorder()
	handler.ConfigHandler(rr, req)
	var cfg struct {
		Layout *config.Layout `json:"layout"`
	}
	if err := json.NewDecoder(rr.Body).Decode(&cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Layout == nil || len(cfg.Layout.Pages) != len(config.LayoutComponents) {
		t.Fatalf("undeclared layout must expose the default: %+v", cfg.Layout)
	}
}
