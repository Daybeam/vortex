//go:build !android

package sandbox

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/daybeam/vortex/client"
	"github.com/daybeam/vortex/pkg/env"
)

// LocalProvider implements SandboxProvider using local OS resource limits (ADDED 2026-09-02).
type LocalProvider struct {
	outputBase string
}

func NewLocalProvider(outputBase string) *LocalProvider {
	return &LocalProvider{outputBase: outputBase}
}

// writeScript creates a temporary script file and returns its path plus the
// interpreter command and any interpreter-level args (e.g. ["run"] for bun).
// The caller is responsible for removing scriptPath.
func (p *LocalProvider) writeScript(req ExecRequest) (scriptPath, interpreter string, interpArgs []string, err error) {
	id := "sb_" + uuid.New().String()[:8]
	ext := ""

	switch req.Language {
	case "python":
		ext = ".py"
		interpreter = env.GetPythonCmd()
	case "node":
		ext = ".js"
		interpreter = "node"
	case "bun":
		ext = ".ts"
		interpreter = "bun"
		interpArgs = []string{"run"}
	case "lua":
		ext = ".lua"
		interpreter = "lua"
	default:
		return "", "", nil, fmt.Errorf("local-sandbox: unsupported language: %s", req.Language)
	}

	tempDir := filepath.Join(p.outputBase, "sandbox_tmp")
	os.MkdirAll(tempDir, 0755)
	scriptPath = filepath.Join(tempDir, id+ext)
	if err := os.WriteFile(scriptPath, []byte(req.Script), 0644); err != nil {
		return "", "", nil, fmt.Errorf("local-sandbox: failed to write script: %w", err)
	}
	return scriptPath, interpreter, interpArgs, nil
}

// sandboxEnvWhitelist is everything a script legitimately needs to run.
//
// audit S2 (2026-12-22): this used to be os.Environ() — and when a request
// carried no EnvVars at all, cmd.Env stayed nil, which means "inherit the whole
// parent environment". Either way a single execute_code call could read every
// host secret: OPENAI_API_KEY, GEMINI_API_KEY, ANTHROPIC_API_KEY, cloud
// credentials, operator tokens. A downstream that can steer one tool call could
// therefore exfiltrate the very keys that pay for it. Toolchain paths stay
// because scripts that run `go`/`node` need them; anything ending in KEY, TOKEN,
// SECRET or CREDENTIAL never appears here.
var sandboxEnvWhitelist = []string{
	// process basics
	"PATH", "HOME", "USERPROFILE", "TMP", "TEMP", "TMPDIR",
	"LANG", "LC_ALL", "LC_CTYPE",
	"USERNAME", "USER", "SHELL",
	// Windows process/runtime
	"SYSTEMROOT", "WINDIR", "COMSPEC", "PATHEXT", "SystemDrive",
	"PROCESSOR_ARCHITECTURE", "NUMBER_OF_PROCESSORS",
	// toolchains (paths only — none of these carry a credential)
	"GOPATH", "GOROOT", "GOCACHE", "GOFLAGS", "GOMODCACHE",
	"NODE_PATH", "NPM_CONFIG_CACHE", "PYTHONIOENCODING",
}

// sandboxPassthroughEnv restores the pre-S2 behaviour for the rare script that
// genuinely needs an arbitrary host variable. Explicitly opt in; a silent
// breakage would be worse than a documented escape hatch.
const sandboxPassthroughEnv = "VORTEX_SANDBOX_ENV_PASSTHROUGH"

// sandboxedEnv builds the child environment: whitelist + the caller's explicit
// EnvVars (which win on collision). Never returns nil, so the child never falls
// back to inheriting the parent environment.
func sandboxedEnv(req ExecRequest) []string {
	if os.Getenv(sandboxPassthroughEnv) == "1" {
		e := os.Environ()
		for k, v := range req.EnvVars {
			e = append(e, k+"="+v)
		}
		return e
	}
	merged := make(map[string]string, len(sandboxEnvWhitelist)+len(req.EnvVars))
	for _, k := range sandboxEnvWhitelist {
		if v, ok := os.LookupEnv(k); ok && v != "" {
			merged[k] = v
		}
	}
	for k, v := range req.EnvVars {
		merged[k] = v
	}
	keys := make([]string, 0, len(merged))
	for k := range merged {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+merged[k])
	}
	return out
}

// runSandboxedCommand starts cmd with env vars and resource limits applied,
// waits for it to finish, and returns the captured result.
func runSandboxedCommand(ctx context.Context, cmd *exec.Cmd, req ExecRequest, startTime time.Time) (*ExecResult, error) {
	cmd.Env = sandboxedEnv(req)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("local-sandbox: failed to start: %w", err)
	}

	if req.MemoryMB > 0 || req.Timeout > 0 {
		constraints := client.SandboxConstraints{
			MaxMemoryBytes: req.MemoryMB * 1024 * 1024,
			MaxCPUSeconds:  uint64(req.Timeout.Seconds()),
			KillOnClose:    true,
		}
		cleanup, err := client.ApplySandbox(cmd.Process.Pid, constraints)
		if err == nil {
			defer cleanup()
		} else {
			fmt.Fprintf(os.Stderr, "[local-sandbox] WARNING: failed to apply limits to pid=%d: %v\n", cmd.Process.Pid, err)
		}
	}

	err := cmd.Wait()
	exitCode := 0
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = -1
		}
	}

	return &ExecResult{
		Stdout:   stdout.String(),
		Stderr:   stderr.String(),
		ExitCode: exitCode,
		Duration: time.Since(startTime),
	}, nil
}

func (p *LocalProvider) Execute(ctx context.Context, req ExecRequest) (*ExecResult, error) {
	startTime := time.Now()

	scriptPath, interpreter, interpArgs, err := p.writeScript(req)
	if err != nil {
		return nil, err
	}
	defer os.Remove(scriptPath)

	cmdArgs := append(interpArgs, scriptPath)
	cmd := exec.CommandContext(ctx, interpreter, cmdArgs...)
	// Set working directory when provided (defect 5 fix: harness-bench report §3).
	// When Dir is empty, the provider's default cwd is used (backward compatible).
	if req.Dir != "" {
		cmd.Dir = req.Dir
	}
	return runSandboxedCommand(ctx, cmd, req, startTime)
}

func (p *LocalProvider) CloseSession(sessionID string) error {
	// LocalProvider doesn't support long-lived REPL sessions in this phase
	return nil
}

func (p *LocalProvider) HealthCheck(ctx context.Context) error {
	return nil
}

func (p *LocalProvider) ApplyExistingSandbox(pid int, memoryMB uint64, cpuSecs uint64) (func(), error) {
	constraints := client.SandboxConstraints{
		MaxMemoryBytes: memoryMB * 1024 * 1024,
		MaxCPUSeconds:  cpuSecs,
		KillOnClose:    true,
	}
	return client.ApplySandbox(pid, constraints)
}
