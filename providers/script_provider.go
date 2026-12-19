package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/daybeam/vortex/config"
	"github.com/daybeam/vortex/pkg/interfaces"
	"github.com/daybeam/vortex/pkg/pluginverify"
	"github.com/daybeam/vortex/pkg/safelimits"
	lua "github.com/yuin/gopher-lua"
)

// maxFileReadBytes caps fs.read at 1 MiB — config/data files, not API responses.
const maxFileReadBytes = 1 << 20

// ScriptProvider adapts a Lua script into the Provider interface.
// The Lua script must define a global `provider` table with `name` (string)
// and `complete` (function) fields.
type ScriptProvider struct {
	cfg           *config.ProviderConfig
	client        *http.Client
	scriptPath    string
	workspaceRoot string // if set, Lua scripts get fs.read access scoped to this dir
	mu            sync.RWMutex
	vm            *lua.LState
	lastLoaded    time.Time
}

// NewScriptProvider creates a new ScriptProvider by loading the given Lua script.
func NewScriptProvider(cfg *config.ProviderConfig, scriptPath string) (*ScriptProvider, error) {
	workspaceRoot, _ := cfg.Extra["workspace_root"].(string)
	sp := &ScriptProvider{
		cfg:           cfg,
		client:        &http.Client{Timeout: 120 * time.Second, Transport: ssrfSafeTransport()},
		scriptPath:    scriptPath,
		workspaceRoot: workspaceRoot,
	}
	if err := sp.loadScript(); err != nil {
		return nil, fmt.Errorf("load script %s: %w", scriptPath, err)
	}
	return sp, nil
}

func init() {
	RegisterProviderFactory("script", func(cfg *config.ProviderConfig, _ config.ExternalRuntimes) (Provider, error) {
		scriptPath, _ := cfg.Extra["script_path"].(string)
		if scriptPath == "" {
			return nil, fmt.Errorf("script provider requires extra.script_path")
		}
		if hash, _ := cfg.Extra["sha256"].(string); hash != "" {
			if err := pluginverify.VerifyScriptIntegrity(scriptPath, hash); err != nil {
				return nil, fmt.Errorf("script provider: %w", err)
			}
		}
		return NewScriptProvider(cfg, scriptPath)
	})
}

// Name returns the provider name defined in the Lua script.
func (sp *ScriptProvider) Name() string {
	sp.mu.RLock()
	defer sp.mu.RUnlock()

	prov := sp.vm.GetGlobal("provider")
	if tbl, ok := prov.(*lua.LTable); ok {
		if name, ok := tbl.RawGetString("name").(lua.LString); ok {
			return string(name)
		}
	}
	return "script"
}

// Complete calls the Lua provider.complete(req) function.
func (sp *ScriptProvider) Complete(ctx context.Context, req CompleteRequest) (*ProviderResponse, error) {
	// gopher-lua LState is NOT thread-safe; use exclusive Lock, not RLock.
	sp.mu.Lock()
	defer sp.mu.Unlock()

	// Build request table
	reqTable := sp.vm.NewTable()
	reqTable.RawSetString("system", lua.LString(req.System))
	reqTable.RawSetString("user", lua.LString(req.User))
	reqTable.RawSetString("model", lua.LString(req.Model))
	reqTable.RawSetString("max_tokens", lua.LNumber(req.MaxTokens))

	// Get provider.complete function
	prov := sp.vm.GetGlobal("provider")
	provTbl, ok := prov.(*lua.LTable)
	if !ok {
		return nil, fmt.Errorf("script does not define a 'provider' table")
	}
	completeFn := provTbl.RawGetString("complete")
	if completeFn.Type() != lua.LTFunction {
		return nil, fmt.Errorf("provider.complete is not a function")
	}

	// Call: result, err = provider.complete(req)
	if err := sp.vm.CallByParam(lua.P{
		Fn:      completeFn,
		NRet:    2,
		Protect: true,
	}, reqTable); err != nil {
		return nil, fmt.Errorf("lua error: %w", err)
	}

	// Pop return values (in reverse order on stack)
	errVal := sp.vm.Get(-1)
	resultVal := sp.vm.Get(-2)
	sp.vm.Pop(2)

	// Check for error
	if errVal != lua.LNil {
		if errStr, ok := errVal.(lua.LString); ok {
			errMsg := string(errStr)
			if isRateLimitError(errMsg) {
				return nil, &RateLimitError{Msg: errMsg}
			}
			return nil, &ProviderError{Msg: errMsg}
		}
	}

	// Parse result table
	resultTbl, ok := resultVal.(*lua.LTable)
	if !ok {
		return nil, fmt.Errorf("provider.complete must return a table as first value, got %s", resultVal.Type())
	}

	resp := &ProviderResponse{}
	if text, ok := resultTbl.RawGetString("text").(lua.LString); ok {
		resp.Text = string(text)
	}
	if stopReason, ok := resultTbl.RawGetString("stop_reason").(lua.LString); ok {
		resp.StopReason = string(stopReason)
	}

	// Parse tool_calls if present
	if toolCallsVal := resultTbl.RawGetString("tool_calls"); toolCallsVal != lua.LNil {
		if toolCallsTbl, ok := toolCallsVal.(*lua.LTable); ok {
			toolCallsTbl.ForEach(func(_ lua.LValue, v lua.LValue) {
				if tc, ok := v.(*lua.LTable); ok {
					call := ToolCall{}
					if name, ok := tc.RawGetString("name").(lua.LString); ok {
						call.Name = string(name)
					}
					if callID, ok := tc.RawGetString("call_id").(lua.LString); ok {
						call.CallID = string(callID)
					}
					if args := tc.RawGetString("arguments"); args != lua.LNil {
						call.Arguments = luaTableToMap(args)
					}
					resp.ToolCalls = append(resp.ToolCalls, call)
				}
			})
		}
	}

	return resp, nil
}

// ListModels calls the Lua provider.discover() function if the script defines one.
// This implements the optional interfaces.ModelLister interface.
// If the script does not define a discover function, returns an error.
func (sp *ScriptProvider) ListModels(ctx context.Context) ([]interfaces.ModelInfo, error) {
	sp.mu.Lock()
	defer sp.mu.Unlock()

	prov := sp.vm.GetGlobal("provider")
	provTbl, ok := prov.(*lua.LTable)
	if !ok {
		return nil, fmt.Errorf("script does not define a 'provider' table")
	}
	discoverFn := provTbl.RawGetString("discover")
	if discoverFn.Type() != lua.LTFunction {
		return nil, fmt.Errorf("provider.discover is not defined — this script does not support model listing")
	}

	// Call: models, err = provider.discover()
	if err := sp.vm.CallByParam(lua.P{
		Fn:      discoverFn,
		NRet:    2,
		Protect: true,
	}); err != nil {
		return nil, fmt.Errorf("lua error in discover: %w", err)
	}

	errVal := sp.vm.Get(-1)
	modelsVal := sp.vm.Get(-2)
	sp.vm.Pop(2)

	// Non-nil error from Lua: return it (the Lua side may still return a fallback table,
	// but the error signals "this is a fallback, not live data" — the caller decides).
	var luaErr string
	if errVal != lua.LNil {
		if errStr, ok := errVal.(lua.LString); ok {
			luaErr = string(errStr)
		}
	}

	modelsTbl, ok := modelsVal.(*lua.LTable)
	if !ok {
		return nil, fmt.Errorf("provider.discover must return a table as first value, got %s", modelsVal.Type())
	}

	var result []interfaces.ModelInfo
	modelsTbl.ForEach(func(_ lua.LValue, v lua.LValue) {
		entry, ok := v.(*lua.LTable)
		if !ok {
			return
		}
		mi := interfaces.ModelInfo{}
		if id, ok := entry.RawGetString("id").(lua.LString); ok {
			mi.ID = string(id)
		}
		if name, ok := entry.RawGetString("name").(lua.LString); ok {
			mi.Name = string(name)
		}
		if ctx, ok := entry.RawGetString("ctx").(lua.LNumber); ok {
			mi.ContextWindow = int(ctx)
		}
		if out, ok := entry.RawGetString("out").(lua.LNumber); ok {
			mi.MaxOutput = int(out)
		}
		// mult (credit multiplier) and tags go into Metadata — provider-specific, not standardized
		meta := map[string]any{}
		if mult := entry.RawGetString("mult"); mult != lua.LNil {
			if n, ok := mult.(lua.LNumber); ok {
				meta["credit_multiplier"] = float64(n)
			}
		}
		if tags, ok := entry.RawGetString("tags").(lua.LString); ok && string(tags) != "" {
			meta["tags"] = string(tags)
		}
		if len(meta) > 0 {
			mi.Metadata = meta
		}
		if mi.ID != "" {
			result = append(result, mi)
		}
	})

	if len(result) == 0 {
		return nil, fmt.Errorf("discover returned 0 models%s", func() string {
			if luaErr != "" {
				return ": " + luaErr
			}
			return ""
		}())
	}

	return result, nil
}

// StreamComplete is a fallback that delegates to Complete for ScriptProvider.
func (sp *ScriptProvider) StreamComplete(ctx context.Context, req CompleteRequest, onChunk func(string) error) (*ProviderResponse, error) {
	resp, err := sp.Complete(ctx, req)
	if err != nil {
		return nil, err
	}
	if err := onChunk(resp.Text); err != nil {
		return nil, err
	}
	return resp, nil
}

func (sp *ScriptProvider) Embed(ctx context.Context, text string) ([]float32, error) {
	return nil, fmt.Errorf("embeddings not supported by ScriptProvider")
}

// Reload reloads the Lua script from disk (hot-reload).
func (sp *ScriptProvider) Reload() error {
	sp.mu.Lock()
	defer sp.mu.Unlock()

	// Close old VM
	if sp.vm != nil {
		sp.vm.Close()
	}
	return sp.loadScript()
}

// ScriptPath returns the path to the Lua script file.
func (sp *ScriptProvider) ScriptPath() string {
	return sp.scriptPath
}

// LastLoaded returns when the script was last loaded.
func (sp *ScriptProvider) LastLoaded() time.Time {
	sp.mu.RLock()
	defer sp.mu.RUnlock()
	return sp.lastLoaded
}

// ─── Internal ─────────────────────────────────────────────────────────────

func (sp *ScriptProvider) loadScript() error {
	vm := lua.NewState(lua.Options{
		SkipOpenLibs: true, // Sandboxed: no os, io, etc.
	})
	// Only open safe libraries
	lua.OpenBase(vm)
	lua.OpenString(vm)
	lua.OpenTable(vm)
	lua.OpenMath(vm)

	// Register bridge APIs
	sp.registerBridge(vm)

	// Load script
	if err := vm.DoFile(sp.scriptPath); err != nil {
		vm.Close()
		return err
	}

	// Validate: script must define provider.complete
	prov := vm.GetGlobal("provider")
	provTbl, ok := prov.(*lua.LTable)
	if !ok {
		vm.Close()
		return fmt.Errorf("script must define a global 'provider' table")
	}
	if provTbl.RawGetString("complete").Type() != lua.LTFunction {
		vm.Close()
		return fmt.Errorf("provider table must have a 'complete' function")
	}

	sp.vm = vm
	sp.lastLoaded = time.Now()
	return nil
}

// validateLuaURL blocks SSRF from Lua http.post: rejects non-HTTPS (except
// localhost). IP validation happens at connection time in ssrfSafeTransport
// (audit NEW-3: prevents DNS rebinding TOCTOU race).
// audit S-H2: a Lua provider script must not reach internal metadata services.
func validateLuaURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if u.Scheme != "https" {
		if u.Scheme == "http" && (u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1") {
			return nil // allowed for local dev
		}
		return fmt.Errorf("scheme %q not allowed (use https)", u.Scheme)
	}
	return nil
}

// validateSSRFIPs checks that the resolved IPs are not private/loopback/etc.
// and returns the first safe IP for dialing. Returns an error if the list is
// empty (audit LOGIC-2: NODATA fail-closed) or contains a blocked IP.
// Extracted from ssrfSafeTransport for direct unit testing — the LOGIC-2
// scenario (empty slice, nil error) cannot be tested via real DNS.
func validateSSRFIPs(host string, ips []net.IPAddr) (net.IP, error) {
	if len(ips) == 0 {
		return nil, fmt.Errorf("SSRF guard: no IP addresses resolved for %s (audit LOGIC-2: fail-closed)", host)
	}
	for _, ip := range ips {
		if ip.IP.IsLoopback() || ip.IP.IsPrivate() || ip.IP.IsLinkLocalUnicast() || ip.IP.IsUnspecified() {
			return nil, fmt.Errorf("SSRF guard: %s resolves to blocked IP %s", host, ip.IP)
		}
	}
	return ips[0].IP, nil
}

// ssrfSafeTransport returns an http.Transport that validates resolved IPs at
// connection time, eliminating the DNS rebinding TOCTOU (audit NEW-3) and
// failing closed on DNS errors (audit NEW-6).
func ssrfSafeTransport() *http.Transport {
	return &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			if host == "localhost" || host == "127.0.0.1" || host == "::1" {
				return (&net.Dialer{}).DialContext(ctx, network, addr)
			}
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, fmt.Errorf("SSRF guard: DNS lookup failed for %s: %w (audit NEW-6: fail-closed)", host, err)
			}
			ip, err := validateSSRFIPs(host, ips)
			if err != nil {
				return nil, err
			}
			return (&net.Dialer{}).DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		},
	}
}

// registerBridge injects Go-provided functions into the Lua VM.
func (sp *ScriptProvider) registerBridge(vm *lua.LState) {
	// ── env(name) ?string ─────────────────────────────────────────────
	vm.SetGlobal("env", vm.NewFunction(func(L *lua.LState) int {
		name := L.CheckString(1)
		// audit S-M5: reject secret env vars to prevent exfiltration via Lua scripts.
		upper := strings.ToUpper(name)
		if strings.Contains(upper, "KEY") || strings.Contains(upper, "SECRET") ||
			strings.Contains(upper, "TOKEN") || strings.Contains(upper, "PASSWORD") ||
			strings.Contains(upper, "CREDENTIAL") {
			L.Push(lua.LString(""))
			return 1
		}
		L.Push(lua.LString(os.Getenv(name)))
		return 1
	}))

	// ── json.encode(table) ?string ────────────────────────────────────
	// ── json.decode(string) ?table ────────────────────────────────────
	jsonMod := vm.NewTable()
	vm.SetField(jsonMod, "encode", vm.NewFunction(func(L *lua.LState) int {
		val := L.CheckAny(1)
		goVal := luaValueToGo(val)
		data, err := json.Marshal(goVal)
		if err != nil {
			L.Push(lua.LNil)
			L.Push(lua.LString(err.Error()))
			return 2
		}
		L.Push(lua.LString(string(data)))
		return 1
	}))
	vm.SetField(jsonMod, "decode", vm.NewFunction(func(L *lua.LState) int {
		str := L.CheckString(1)
		var goVal any
		if err := json.Unmarshal([]byte(str), &goVal); err != nil {
			L.Push(lua.LNil)
			L.Push(lua.LString(err.Error()))
			return 2
		}
		L.Push(goValueToLua(L, goVal))
		return 1
	}))
	vm.SetGlobal("json", jsonMod)

	// ── http.post(url, body, headers) ?(body, status, err) ────────────
	httpMod := vm.NewTable()
	vm.SetField(httpMod, "post", vm.NewFunction(func(L *lua.LState) int {
		url := L.CheckString(1)
		body := L.CheckString(2)
		headersTbl := L.OptTable(3, nil)

		// audit S-H2: validate URL to prevent SSRF (cloud metadata, private IPs).
		if err := validateLuaURL(url); err != nil {
			L.Push(lua.LNil)
			L.Push(lua.LNumber(0))
			L.Push(lua.LString(fmt.Sprintf("url rejected (SSRF protection): %v", err)))
			return 3
		}

		// audit FIX (2026-11-21): was context.Background() with no timeout —
		// a hung remote endpoint could block the Lua goroutine indefinitely.
		// The HTTP client has a 120s timeout, but 30s is a tighter bound for
		// script-initiated HTTP POSTs. Use a dedicated context so the request
		// is cancelled even if the client timeout fires later.
		httpCtx, httpCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer httpCancel()
		httpReq, err := http.NewRequestWithContext(httpCtx, http.MethodPost, url, bytes.NewReader([]byte(body)))
		if err != nil {
			L.Push(lua.LNil)
			L.Push(lua.LNumber(0))
			L.Push(lua.LString(err.Error()))
			return 3
		}

		// Set headers from Lua table
		if headersTbl != nil {
			headersTbl.ForEach(func(k, v lua.LValue) {
				if ks, ok := k.(lua.LString); ok {
					if vs, ok := v.(lua.LString); ok {
						httpReq.Header.Set(string(ks), string(vs))
					}
				}
			})
		}

		resp, err := sp.client.Do(httpReq)
		if err != nil {
			L.Push(lua.LNil)
			L.Push(lua.LNumber(0))
			L.Push(lua.LString(err.Error()))
			return 3
		}
		defer resp.Body.Close()

		// audit H1: cap to prevent OOM from unbounded responses
		respBody, err := io.ReadAll(io.LimitReader(resp.Body, safelimits.MaxResponseBody))
		if err != nil {
			L.Push(lua.LNil)
			L.Push(lua.LNumber(resp.StatusCode))
			L.Push(lua.LString(err.Error()))
			return 3
		}

		L.Push(lua.LString(string(respBody)))
		L.Push(lua.LNumber(resp.StatusCode))
		L.Push(lua.LNil)
		return 3
	}))
	vm.SetGlobal("http", httpMod)

	// ── log.info(msg) / log.error(msg) ─────────────────────────────────
	logMod := vm.NewTable()
	vm.SetField(logMod, "info", vm.NewFunction(func(L *lua.LState) int {
		msg := L.CheckString(1)
		fmt.Fprintf(os.Stderr, "[script:%s] INFO: %s\n", sp.scriptPath, msg)
		return 0
	}))
	vm.SetField(logMod, "error", vm.NewFunction(func(L *lua.LState) int {
		msg := L.CheckString(1)
		fmt.Fprintf(os.Stderr, "[script:%s] ERROR: %s\n", sp.scriptPath, msg)
		return 0
	}))
	vm.SetGlobal("log", logMod)

	// ── fs.read(relativePath) ?(content, err) ─────────────────────────
	// Only available if workspace_root is configured (zero-trust default).
	// Path is containment-checked against workspace_root to prevent traversal.
	if sp.workspaceRoot != "" {
		fsMod := vm.NewTable()
		vm.SetField(fsMod, "read", vm.NewFunction(func(L *lua.LState) int {
			filename := L.CheckString(1)

			// Containment check: resolve and verify path stays within workspaceRoot
			absPath := filepath.Join(sp.workspaceRoot, filename)
			rel, err := filepath.Rel(sp.workspaceRoot, absPath)
			if err != nil || strings.HasPrefix(rel, "..") {
				L.Push(lua.LNil)
				L.Push(lua.LString("path escapes workspace root"))
				return 2
			}

			data, err := os.ReadFile(absPath)
			if err != nil {
				L.Push(lua.LNil)
				L.Push(lua.LString(err.Error()))
				return 2
			}
			if len(data) > maxFileReadBytes {
				data = data[:maxFileReadBytes]
			}

			L.Push(lua.LString(string(data)))
			L.Push(lua.LNil)
			return 2
		}))
		vm.SetGlobal("fs", fsMod)
	}
}

// ─── Lua ?Go value conversion ───────────────────────────────────────────

// luaValueToGo converts a Lua value to a Go value for JSON serialization.
func luaValueToGo(val lua.LValue) any {
	switch v := val.(type) {
	case *lua.LNilType:
		return nil
	case lua.LBool:
		return bool(v)
	case lua.LNumber:
		f := float64(v)
		if f == float64(int64(f)) {
			return int64(f)
		}
		return f
	case lua.LString:
		return string(v)
	case *lua.LTable:
		return luaTableToInterface(v)
	default:
		return fmt.Sprintf("%v", v)
	}
}

// luaTableToInterface converts a Lua table to either a Go slice (array) or map.
func luaTableToInterface(tbl *lua.LTable) any {
	// Check if it's an array (sequential integer keys starting from 1)
	maxN := tbl.MaxN()
	if maxN > 0 {
		arr := make([]any, 0, maxN)
		for i := 1; i <= maxN; i++ {
			arr = append(arr, luaValueToGo(tbl.RawGetInt(i)))
		}
		return arr
	}
	// Otherwise treat as map
	m := make(map[string]any)
	tbl.ForEach(func(k, v lua.LValue) {
		if ks, ok := k.(lua.LString); ok {
			m[string(ks)] = luaValueToGo(v)
		}
	})
	return m
}

// luaTableToMap is a convenience for extracting map[string]any from a Lua value.
func luaTableToMap(val lua.LValue) map[string]any {
	if tbl, ok := val.(*lua.LTable); ok {
		result := make(map[string]any)
		tbl.ForEach(func(k, v lua.LValue) {
			if ks, ok := k.(lua.LString); ok {
				result[string(ks)] = luaValueToGo(v)
			}
		})
		return result
	}
	return nil
}

// goValueToLua converts a Go value (from json.Unmarshal) to a Lua value.
func goValueToLua(L *lua.LState, val any) lua.LValue {
	switch v := val.(type) {
	case nil:
		return lua.LNil
	case bool:
		return lua.LBool(v)
	case float64:
		return lua.LNumber(v)
	case string:
		return lua.LString(v)
	case []any:
		tbl := L.NewTable()
		for _, item := range v {
			tbl.Append(goValueToLua(L, item))
		}
		return tbl
	case map[string]any:
		tbl := L.NewTable()
		for key, item := range v {
			tbl.RawSetString(key, goValueToLua(L, item))
		}
		return tbl
	default:
		return lua.LString(fmt.Sprintf("%v", v))
	}
}

// isRateLimitError checks if an error message indicates rate limiting.
func isRateLimitError(msg string) bool {
	return len(msg) >= 12 && msg[:12] == "RATE_LIMITED"
}
