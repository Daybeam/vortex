package core

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image/png"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/daybeam/vortex/client"
	"github.com/daybeam/vortex/config"
	"github.com/daybeam/vortex/core/obs"
	"github.com/daybeam/vortex/providers"
	"github.com/daybeam/vortex/schemas"
)

type vdaLifecycleProvider struct {
	mu       sync.Mutex
	requests []schemas.CompleteRequest
	script   []*schemas.ProviderResponse
}

func (p *vdaLifecycleProvider) next(req schemas.CompleteRequest) *schemas.ProviderResponse {
	p.mu.Lock()
	defer p.mu.Unlock()
	idx := len(p.requests)
	p.requests = append(p.requests, req)
	return p.script[idx%len(p.script)]
}

func (p *vdaLifecycleProvider) Name() string { return "mock-vda-lifecycle" }
func (p *vdaLifecycleProvider) CountTokens(_ context.Context, text string) (int, error) {
	return len(text) / 4, nil
}
func (p *vdaLifecycleProvider) Complete(_ context.Context, req schemas.CompleteRequest) (*schemas.ProviderResponse, error) {
	return p.next(req), nil
}
func (p *vdaLifecycleProvider) StreamComplete(_ context.Context, req schemas.CompleteRequest, _ func(string) error) (*schemas.ProviderResponse, error) {
	return p.next(req), nil
}
func (p *vdaLifecycleProvider) Embed(_ context.Context, _ string) ([]float32, error) {
	return nil, nil
}
func (p *vdaLifecycleProvider) requestSnapshot() []schemas.CompleteRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]schemas.CompleteRequest(nil), p.requests...)
}

func TestF6_MCPHelperProcess(t *testing.T) {
	if os.Getenv("VORTEX_F6_MCP_HELPER") != "1" {
		return
	}
	imagePath := os.Getenv("VORTEX_F6_SCREENSHOT")
	image, err := os.ReadFile(imagePath)
	if err != nil {
		return
	}
	toolName := os.Getenv("VORTEX_F6_SCREENSHOT_TOOL")
	if toolName == "" {
		toolName = "capture_screenshot"
	}
	scanner := bufio.NewScanner(os.Stdin)
	encoder := json.NewEncoder(os.Stdout)
	for scanner.Scan() {
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &req); err != nil {
			continue
		}
		if req.ID == nil {
			continue
		}
		var result any
		switch req.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": "2025-03-26"}
		case "tools/list":
			result = map[string]any{"tools": []map[string]any{
				{"name": "click", "inputSchema": map[string]any{"type": "object"}},
				{"name": toolName, "inputSchema": map[string]any{"type": "object"}},
			}}
		case "tools/call":
			if toolName == "screenshot" {
				result = map[string]any{"content": []any{
					map[string]any{"type": "text", "text": "screenshot captured"},
					map[string]any{"type": "image", "data": base64.StdEncoding.EncodeToString(image), "mimeType": "image/png"},
				}}
			} else {
				result = schemas.SubagentOutput{
					Status:     schemas.StatusOK,
					Confidence: 1,
					Result:     map[string]any{"content": "clicked"},
					Attachments: []schemas.Attachment{{
						MimeType: "image/png", Path: imagePath, Label: "screen",
					}},
				}
			}
		default:
			result = map[string]any{}
		}
		_ = encoder.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}
}

// F6 regression: ENGINE_EVAL_VALIDATION_PLAN-2026-11-27.md — drive the real
// spawn loop through a state-changing tool and prove the forced screenshot is
// hashed and attached to the next provider request.
func TestF6_SpawnLoopHashesAndAttachesCapturedScreenshot(t *testing.T) {
	for _, tt := range []struct {
		name string
		tool string
	}{
		{name: "file attachment", tool: "capture_screenshot"},
		{name: "ghost-driver MCP image content", tool: "screenshot"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			testF6SpawnLoopHashesAndAttachesScreenshot(t, tt.tool)
		})
	}
}

func testF6SpawnLoopHashesAndAttachesScreenshot(t *testing.T, toolName string) {
	engine := newLifecycleEngine(t)
	imagePath := filepath.Join(t.TempDir(), "screen.png")
	image := []byte("f6-screenshot-bytes")
	if err := os.WriteFile(imagePath, image, 0600); err != nil {
		t.Fatal(err)
	}

	provider := &vdaLifecycleProvider{script: []*schemas.ProviderResponse{
		{ToolCalls: []schemas.ToolCall{{Name: "click", CallID: "click-1", Arguments: map[string]any{"x": 1}}}},
		lifecycleFinal("ok"),
	}}
	cfg := &config.ProviderConfig{Provider: "mock-vda-lifecycle", BaseURL: "mock://vda-lifecycle", Model: "vda-1"}
	registerSpinProvider(t, cfg, provider)
	engine.Mu.Lock()
	engine.registry.Mu.Lock()
	if engine.registry.MCPs == nil {
		engine.registry.MCPs = make(map[string]*config.MCPDef)
	}
	engine.registry.Providers["vda-life"] = cfg
	engine.registry.DefaultProvider = "vda-life"
	engine.registry.Roles["worker"].Provider = "vda-life"
	engine.registry.Roles["worker"].BoundMCPBindings = []config.MCPBinding{{MCPID: "vda"}}
	engine.registry.MCPs["vda"] = &config.MCPDef{
		ID: "vda", Command: os.Args[0], Args: []string{"-test.run=^TestF6_MCPHelperProcess$"},
		AvailableTools: []string{"click", toolName}, MountPolicy: config.MountPolicyOpen,
	}
	engine.registry.Mu.Unlock()
	engine.Mu.Unlock()

	cli, err := client.NewMCPClient(os.Args[0], []string{"-test.run=^TestF6_MCPHelperProcess$"}, "", map[string]string{
		"VORTEX_F6_MCP_HELPER":      "1",
		"VORTEX_F6_SCREENSHOT":      imagePath,
		"VORTEX_F6_SCREENSHOT_TOOL": toolName,
	}, nil)
	if err != nil {
		t.Fatalf("NewMCPClient: %v", err)
	}
	engine.spawner.mcpMgr.mu.Lock()
	engine.spawner.mcpMgr.processCache["vda"] = cli
	engine.spawner.mcpMgr.mu.Unlock()
	t.Cleanup(engine.spawner.mcpMgr.CloseAll)

	oldBus := obs.DefaultBus
	obs.DefaultBus = obs.NewEventBus()
	t.Cleanup(func() { obs.DefaultBus = oldBus })
	events := make(chan obs.AgentEvent, 8)
	unsubscribe := obs.DefaultBus.SubscribeWithCancel(string(obs.EventVDACapture), func(event obs.AgentEvent) error {
		events <- event
		return nil
	})
	t.Cleanup(unsubscribe)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	result, err := engine.spawner.Spawn(ctx, &SpawnRequest{
		TaskID: "task-f6-lifecycle", StepID: "s1", RoleID: "worker", Task: "click the button",
		SubmitterIsAdmin: true,
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	if result == nil || result.Output.Status != schemas.StatusOK {
		t.Fatalf("result=%+v, want status ok", result)
	}

	requests := provider.requestSnapshot()
	if len(requests) != 2 {
		t.Fatalf("provider requests=%d, want 2", len(requests))
	}
	select {
	case event := <-events:
		if got := event.Payload["capture_status"]; got != "captured" {
			t.Fatalf("capture_status=%v, want captured; payload=%v", got, event.Payload)
		}
		refs, _ := event.Payload["attachments"].([]map[string]string)
		if len(refs) != 1 || refs[0]["sha256"] != fmt.Sprintf("%x", sha256.Sum256(image)) {
			t.Fatalf("capture refs=%v, want screenshot sha256", refs)
		}
	default:
		t.Fatal("vda_capture event was not emitted")
	}
	if len(requests[1].Attachments) != 1 {
		t.Fatalf("second request attachments=%+v, want captured screenshot", requests[1].Attachments)
	}
	att := requests[1].Attachments[0]
	gotImage, err := os.ReadFile(att.Path)
	if err != nil {
		t.Fatalf("read captured screenshot: %v", err)
	}
	if att.MimeType != "image/png" || !bytes.Equal(gotImage, image) {
		t.Fatalf("second request screenshot=%+v bytes=%q, want original PNG bytes", att, gotImage)
	}
}

// F6 live regression: set VORTEX_F6_GHOST_DRIVER to a ghost-driver
// executable to drive an isolated managed Chrome through the production loop.
func TestF6_GhostDriverManagedBrowserSpawnLoop(t *testing.T) {
	ghostPath := os.Getenv("VORTEX_F6_GHOST_DRIVER")
	if ghostPath == "" {
		t.Skip("set VORTEX_F6_GHOST_DRIVER to run the live ghost-driver regression")
	}
	chromePath := os.Getenv("VORTEX_F6_CHROME_PATH")
	if chromePath == "" {
		t.Skip("set VORTEX_F6_CHROME_PATH to run the live ghost-driver regression")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve CDP port: %v", err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()

	profileDir := t.TempDir()
	chromeLog, err := os.CreateTemp(t.TempDir(), "chrome-*.log")
	if err != nil {
		t.Fatalf("create Chrome diagnostic log: %v", err)
	}
	chromeCmd := exec.Command(chromePath,
		fmt.Sprintf("--remote-debugging-port=%d", port),
		"--user-data-dir="+profileDir,
		"--headless=new",
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-blink-features=AutomationControlled",
		"about:blank",
	)
	chromeCmd.Stdout = chromeLog
	chromeCmd.Stderr = chromeLog
	if err := chromeCmd.Start(); err != nil {
		chromeLog.Close()
		t.Fatalf("start isolated Chrome: %v", err)
	}
	if err := chromeLog.Close(); err != nil {
		t.Fatalf("close parent Chrome diagnostic log: %v", err)
	}
	t.Cleanup(func() {
		_ = client.KillProcessTreeByPID(chromeCmd.Process.Pid)
		_ = chromeCmd.Wait()
	})
	cdpDeadline := time.Now().Add(20 * time.Second)
	for {
		conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 200*time.Millisecond)
		if err == nil {
			conn.Close()
			break
		}
		if time.Now().After(cdpDeadline) {
			output, _ := os.ReadFile(chromeLog.Name())
			t.Fatalf("isolated Chrome did not open CDP: %v; output: %s", err, output)
		}
		time.Sleep(100 * time.Millisecond)
	}

	engine := newLifecycleEngine(t)
	provider := &vdaLifecycleProvider{script: []*providers.ProviderResponse{
		{ToolCalls: []schemas.ToolCall{{Name: "click", CallID: "ghost-click", Arguments: map[string]any{"x": 120, "y": 140}}}},
		lifecycleFinal("ok"),
	}}
	cfg := &config.ProviderConfig{Provider: "mock-vda-life", BaseURL: "mock://vda-life", Model: "vda-1"}
	registerSpinProvider(t, cfg, provider)
	engine.Mu.Lock()
	engine.registry.Mu.Lock()
	if engine.registry.MCPs == nil {
		engine.registry.MCPs = make(map[string]*config.MCPDef)
	}
	engine.registry.Providers["vda-life"] = cfg
	engine.registry.DefaultProvider = "vda-life"
	engine.registry.Roles["worker"].Provider = "vda-life"
	engine.registry.Roles["worker"].BoundMCPBindings = []config.MCPBinding{{MCPID: "ghost"}}
	engine.registry.MCPs["ghost"] = &config.MCPDef{
		ID: "ghost", Command: ghostPath,
		AvailableTools: []string{"click", "screenshot"}, MountPolicy: config.MountPolicyOpen,
	}
	engine.registry.Mu.Unlock()
	engine.Mu.Unlock()

	stateDir := t.TempDir()
	configDir := t.TempDir()
	cli, err := client.NewMCPClient(ghostPath, nil, "", map[string]string{
		"GHOST_STATE_DIR":  stateDir,
		"GHOST_CONFIG_DIR": configDir,
		"GHOST_AUDIT_LOG":  filepath.Join(stateDir, "audit.jsonl"),
	}, nil)
	if err != nil {
		t.Fatalf("NewMCPClient: %v", err)
	}
	engine.spawner.mcpMgr.mu.Lock()
	engine.spawner.mcpMgr.processCache["ghost"] = cli
	engine.spawner.mcpMgr.mu.Unlock()
	t.Cleanup(engine.spawner.mcpMgr.CloseAll)

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	if err := cli.Initialize(ctx, "2025-03-26"); err != nil {
		t.Fatalf("initialize ghost-driver: %v", err)
	}
	call := func(name string, arguments map[string]any) {
		t.Helper()
		result, err := cli.SendRequest(ctx, "tools/call", map[string]any{"name": name, "arguments": arguments})
		if err != nil {
			t.Fatalf("ghost-driver %s: %v", name, err)
		}
		if out, ok := result.(map[string]any); ok && out["isError"] == true {
			t.Fatalf("ghost-driver %s returned an error: %v", name, result)
		}
	}
	call("connect_browser", map[string]any{
		"mode": "attached", "devtools_http": fmt.Sprintf("http://127.0.0.1:%d", port), "stealth": "false",
	})
	call("navigate", map[string]any{"url": "data:text/html,%3Cstyle%3Ebody%7Bmargin:0;background:rgb(238,244,255)%7D.box%7Bmargin:48px;padding:32px;background:white;font:28px%20sans-serif%7D%3C%2Fstyle%3E%3Cdiv%20class%3Dbox%3EF6%20LIVE%20STATE%3C%2Fdiv%3E"})

	oldBus := obs.DefaultBus
	obs.DefaultBus = obs.NewEventBus()
	t.Cleanup(func() { obs.DefaultBus = oldBus })
	events := make(chan obs.AgentEvent, 8)
	unsubscribe := obs.DefaultBus.SubscribeWithCancel(string(obs.EventVDACapture), func(event obs.AgentEvent) error {
		events <- event
		return nil
	})
	t.Cleanup(unsubscribe)

	result, err := engine.spawner.Spawn(ctx, &SpawnRequest{
		TaskID: "task-f6-ghost-live", StepID: "s1", RoleID: "worker", Task: "click the live fixture",
		SubmitterIsAdmin: true,
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	if result == nil || result.Output.Status != schemas.StatusOK {
		t.Fatalf("result=%+v, want status ok", result)
	}
	requests := provider.requestSnapshot()
	if len(requests) != 2 {
		t.Fatalf("provider requests=%d, want two", len(requests))
	}
	if len(requests[1].Attachments) != 1 {
		t.Fatalf("second attachments=%+v, want one live screenshot", requests[1].Attachments)
	}
	attachment := requests[1].Attachments[0]
	data, err := os.ReadFile(attachment.Path)
	if err != nil {
		t.Fatalf("read live screenshot: %v", err)
	}
	image, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("decode live screenshot: %v", err)
	}
	if image.Bounds().Dx() == 0 || image.Bounds().Dy() == 0 {
		t.Fatal("live screenshot has empty dimensions")
	}
	select {
	case event := <-events:
		if event.Payload["capture_status"] != "captured" {
			t.Fatalf("capture event=%+v, want captured", event.Payload)
		}
	default:
		t.Fatal("live screenshot capture event was not emitted")
	}
}

var _ providers.Provider = (*vdaLifecycleProvider)(nil)
