package core

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/daybeam/vortex/client"
	"github.com/daybeam/vortex/core/jit"
	"github.com/daybeam/vortex/core/sandbox"
	"github.com/daybeam/vortex/core/skeleton"
	"github.com/daybeam/vortex/pkg/observability"
	"github.com/daybeam/vortex/schemas"
)

// sandboxProvider (M3, 2026-10-25): when non-nil, execute_code routes through
// the SandboxProvider factory for OS-level isolation (bwrap/docker). Set at
// startup via SetSandboxProvider. Default = nil = raw exec + ApplySandbox.
var sandboxProvider sandbox.SandboxProvider

// SetSandboxProvider wires the SandboxProvider factory into execute_code.
// Call at startup: SetSandboxProvider(sandbox.SelectSandboxProvider(reg, outputBase)).
// nil or local provider = backward-compatible raw exec.
func SetSandboxProvider(p sandbox.SandboxProvider) { sandboxProvider = p }

var CoreToolNames = map[string]bool{
	"write_file":     true,
	"read_file":      true,
	"execute_code":   true,
	"decompress":     true,
	"search_archive": true,
	"batch_replace":  true,
}

// coreToolDefs is computed once at package init. audit fix P1: previously
// CoreToolDefinitions() allocated a fresh slice + ~30 nested maps on every
// call (every tool dispatch). All callers are read-only, so a shared var is
// safe and eliminates the per-dispatch allocation.
var coreToolDefs = []schemas.ToolDefinition{
	{
		Name:        "write_file",
		Description: "Write content to a file under the current task's output directory. Path is relative (e.g. 'report.json', 'sub/dir/output.txt'). Cannot write outside the task directory.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":    map[string]any{"type": "string", "description": "Relative path within the task output directory"},
				"content": map[string]any{"type": "string", "description": "File content (text or JSON string)"},
			},
			"required": []string{"path", "content"},
		},
	},
	{
		Name:        "read_file",
		Description: "Read a file from the current task's output directory. Path is relative. Large files are auto-truncated with head+tail summary. Use mode='summary' for a structural skeleton with line numbers (JSON keys, HTML tags, code symbols). Use start_line/end_line to read a specific line range (1-indexed) — essential for batch-reading large files that exceed the model's context window.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":       map[string]any{"type": "string", "description": "Relative path within the task output directory"},
				"mode":       map[string]any{"type": "string", "description": "Read mode: 'full' (default) or 'summary' (structural skeleton with line numbers)"},
				"start_line": map[string]any{"type": "integer", "description": "First line to read (1-indexed). If omitted, starts from line 1."},
				"end_line":   map[string]any{"type": "integer", "description": "Last line to read (1-indexed, inclusive). If omitted, reads to end."},
			},
			"required": []string{"path"},
		},
	},
	{
		Name:        "execute_code",
		Description: "Execute code in a sandboxed environment. Supports: python, node, bun, lua, js. js/lua run in-process (embedded, offline-capable); python/node/bun require a sandbox runtime. Returns stdout, stderr, and exit code.\n\nPREFER execute_code over multiple read_file calls when:\n- Counting functions/lines/patterns across many files\n- Extracting structured data from logs/JSON/CSV\n- Comparing or aggregating file contents\nOne script replaces N read_file calls and saves Nx context.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"code":     map[string]any{"type": "string", "description": "Code to execute"},
				"language": map[string]any{"type": "string", "description": "Language: python, node, bun, lua, or js (js/lua are embedded, no host runtime needed)", "default": "python"},
			},
			"required": []string{"code"},
		},
	},
	{
		Name:        "decompress",
		Description: "Recover original content from a folded conversation segment. Use this when you need the full details of a past discussion that was compressed into a summary. Returns the original user messages and assistant responses for the specified segment.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"segment_id": map[string]any{"type": "string", "description": "The segment ID to decompress (from the Folded Conversation Segments section)"},
			},
			"required": []string{"segment_id"},
		},
	},
	{
		Name:        "search_archive",
		Description: "Search the context archive for relevant past conversation turns, step summaries, and task history. Use this when you need to recall what was discussed or done previously — especially after context compression. Returns matching summaries ranked by relevance.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{"type": "string", "description": "Natural language query describing what you're looking for (e.g. 'output truncation implementation', 'spawner error handling')"},
				"limit": map[string]any{"type": "integer", "description": "Max results to return (default 5, max 10)", "default": 5},
			},
			"required": []string{"query"},
		},
	},
	{
		Name:        "batch_replace",
		Description: "Atomically replace text in one or more files. Each replacement specifies a file path, the exact text to find (old_str), and the replacement text (new_str). All replacements are validated first (old_str must exist and be unique in the file) and applied atomically — if any replacement fails, ALL changes are rolled back. Use this instead of write_file when you only need to change a few lines, to avoid rewriting the entire file.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"replacements": map[string]any{
					"type":        "array",
					"description": "List of replacement operations",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"file_path": map[string]any{"type": "string", "description": "Path to the file (relative to workspace or absolute)"},
							"old_str":   map[string]any{"type": "string", "description": "Exact text to find. Must be unique in the file."},
							"new_str":   map[string]any{"type": "string", "description": "Text to replace old_str with"},
						},
						"required": []string{"file_path", "old_str", "new_str"},
					},
				},
			},
			"required": []string{"replacements"},
		},
	},
}

func CoreToolDefinitions() []schemas.ToolDefinition {
	return coreToolDefs
}

// writeVerifyHint returns a context-aware hint nudging the model to verify
// its output after write_file. Defect 6 fix (harness-bench §3.6, 2026-10-28):
// the engine lacked a "read back / run after write" closed loop, causing the
// model to write files with bugs (e.g. missing JOIN) and never catch them.
func writeVerifyHint(path string) string {
	ext := strings.ToLower(filepath.Ext(path))
	switch ext {
	case ".py":
		return "Hint: verify with execute_code or read_file before declaring done."
	case ".sql":
		return "Hint: verify with execute_code or read_file before declaring done."
	case ".sh", ".bash":
		return "Hint: verify with execute_code or read_file before declaring done."
	default:
		return "Hint: use read_file to verify content before declaring done."
	}
}

// handleBatchReplace wires ExecuteBatchReplace (core/replace_batch.go) as a
// core tool. Defect 7 fix (harness-bench report §3.7, 2026-10-28): without
// incremental edit, the model must rewrite entire files (26× token waste).
// ExecuteBatchReplace already has atomic commit + rollback.
func handleBatchReplace(args map[string]any, resolve func(string) (string, error)) (string, error) {
	replacementsRaw, _ := args["replacements"].([]any)
	if len(replacementsRaw) == 0 {
		return "", fmt.Errorf("replacements array is required and must not be empty")
	}
	var replacements []ReplacementItem
	for i, raw := range replacementsRaw {
		item, ok := raw.(map[string]any)
		if !ok {
			return "", fmt.Errorf("replacement[%d] is not an object", i)
		}
		filePath, _ := item["file_path"].(string)
		oldStr, _ := item["old_str"].(string)
		newStr, _ := item["new_str"].(string)
		if filePath == "" || oldStr == "" {
			return "", fmt.Errorf("replacement[%d]: file_path and old_str are required", i)
		}
		fullPath, err := resolve(filePath)
		if err != nil {
			return "", fmt.Errorf("replacement[%d]: %v", i, err)
		}
		replacements = append(replacements, ReplacementItem{
			FilePath: fullPath, OldStr: oldStr, NewStr: newStr,
		})
	}
	result, err := ExecuteBatchReplace(BatchReplaceRequest{Replacements: replacements})
	if err != nil {
		return "", err
	}
	return result.Summary, nil
}

// pathResolver resolves relative and absolute paths within the allowed
// task/session directories. Extracted from HandleCoreTool closures to keep
// that function under the 150-line size limit.
type pathResolver struct {
	validator *SafePathValidator
	taskDir   string
}

// resolve maps a relative or absolute path to a full filesystem path.
// Relative paths resolve to SessionRoot (if available) or taskDir.
func (pr *pathResolver) resolve(rel string) (string, error) {
	if filepath.IsAbs(rel) {
		if pr.validator != nil && pr.validator.IsAllowed(rel) {
			return rel, nil
		}
		return "", fmt.Errorf("absolute path %q is outside allowed directories (allowed: %s)", rel, allowedDirsStr(pr.validator, pr.taskDir))
	}
	if pr.validator != nil && pr.validator.SessionRoot != "" {
		sessionPath, err := pr.validator.Resolve("session", rel)
		if err == nil {
			return sessionPath, nil
		}
	}
	if pr.validator != nil {
		return pr.validator.Resolve("task", rel)
	}
	return safeJoin(pr.taskDir, rel)
}

// resolveExisting finds an existing file, searching SessionRoot first, then
// taskDir. Returns an error if the file does not exist in either location.
func (pr *pathResolver) resolveExisting(rel string) (string, error) {
	if filepath.IsAbs(rel) {
		if pr.validator != nil && pr.validator.IsAllowed(rel) {
			return rel, nil
		}
		return "", fmt.Errorf("absolute path %q is outside allowed directories (allowed: %s)", rel, allowedDirsStr(pr.validator, pr.taskDir))
	}
	if pr.validator != nil && pr.validator.SessionRoot != "" {
		sessionPath, err := pr.validator.Resolve("session", rel)
		if err == nil {
			if _, statErr := os.Stat(sessionPath); statErr == nil {
				return sessionPath, nil
			}
		}
	}
	var fallback string
	if pr.validator != nil {
		fallback, _ = pr.validator.Resolve("task", rel)
	} else {
		fallback, _ = safeJoin(pr.taskDir, rel)
	}
	if fallback != "" {
		if _, statErr := os.Stat(fallback); statErr == nil {
			return fallback, nil
		}
	}
	if pr.validator != nil && pr.validator.SessionRoot != "" {
		return "", fmt.Errorf("file not found: %s (searched session and task dirs)", rel)
	}
	return "", fmt.Errorf("file not found: %s", rel)
}

// HandleCoreTool executes a core tool by name. ctx is used for cancellation
// (e.g. execute_code subprocess timeout derives from ctx).
func HandleCoreTool(ctx context.Context, name string, args map[string]any, outputBase, taskID string, validators ...*SafePathValidator) (string, error) {
	taskDir := filepath.Join(outputBase, taskID)
	var validator *SafePathValidator
	if len(validators) > 0 {
		validator = validators[0]
	}

	pr := &pathResolver{validator: validator, taskDir: taskDir}

	switch name {
	case "write_file":
		path, _ := args["path"].(string)
		content, _ := args["content"].(string)
		if path == "" {
			return "", fmt.Errorf("path is required")
		}
		path = ResolveActiveSkillPath(ctx, path)
		// Landing correction (2026-11-03): a relative path whose first segment
		// repeats the workspace directory's own name lands in a nested copy of
		// the workspace, outside the contract, and every layer reports success.
		// See core/write_landing.go for the measurement and the rule's
		// narrowness argument.
		landing := ""
		if corrected, ok := correctNestedSessionPath(path, validator); ok {
			landing = writeLandingNote(path, corrected, validator.SessionRoot)
			path = corrected
		}
		fullPath, err := pr.resolve(path)
		if err != nil {
			return "", err
		}
		if err := os.MkdirAll(filepath.Dir(fullPath), 0755); err != nil {
			return "", fmt.Errorf("failed to create directory: %v", err)
		}
		if err := os.WriteFile(fullPath, []byte(content), 0644); err != nil {
			return "", fmt.Errorf("failed to write file: %v", err)
		}
		// Compute a friendly relative path for the response.
		var rel string
		if validator != nil && validator.SessionRoot != "" {
			rel, _ = filepath.Rel(validator.SessionRoot, fullPath)
		} else {
			rel, _ = filepath.Rel(taskDir, fullPath)
		}
		head := fmt.Sprintf("Written %d bytes to %s\n", len(content), rel)
		if landing != "" {
			head += landing + "\n"
		}
		return head + writeVerifyHint(rel), nil

	case "read_file":
		path, _ := args["path"].(string)
		if path == "" {
			return "", fmt.Errorf("path is required")
		}
		path = ResolveActiveSkillPath(ctx, path)
		fullPath, err := pr.resolveExisting(path)
		if err != nil {
			return "", err
		}
		data, err := os.ReadFile(fullPath)
		if err != nil {
			return "", fmt.Errorf("failed to read file: %v", err)
		}
		mode, _ := args["mode"].(string)
		if mode == "summary" {
			return skeleton.FileSkeleton(data, filepath.Base(path)), nil
		}
		// Line-range reading: extract specific lines for batch-reading large files.
		if out, handled := readFileLineRange(args, data); handled {
			return out, nil
		}
		gated := skeleton.AdaptiveOutputResult(data, path, "orchestrator")
		return string(gated), nil

	case "batch_replace":
		return handleBatchReplace(args, pr.resolveExisting)

	case "execute_code":
		code, _ := args["code"].(string)
		lang, _ := args["language"].(string)
		if lang == "" {
			lang = "python"
		}
		execCwd, cwdErr := execCwdFor(validator, taskDir)
		if cwdErr != nil {
			return "", cwdErr
		}
		result, err := executeCode(ctx, code, lang, execCwd)
		if err != nil {
			return "", fmt.Errorf("execution failed: %v", err)
		}
		out, _ := json.Marshal(result)
		return string(out), nil

	case "decompress":
		// decompress is handled by the Spawner (which has the FoldEngine).
		// If we reach here, the fold engine is not available.
		return "", fmt.Errorf("decompress is not available in this context (no fold engine)")

	case "search_archive":
		// search_archive is handled by the Spawner or ChatHarness (which have
		// the ContextArchive). If we reach here, the archive is not available.
		return "", fmt.Errorf("search_archive is not available in this context (no archive)")

	default:
		return "", fmt.Errorf("unknown core tool: %s", name)
	}
}

// execCwdFor picks the working directory for execute_code and makes sure it
// exists. Preferring SessionRoot keeps the model's relative paths working
// inside the workspace; taskDir is the fallback.
//
// The MkdirAll is the fix, not decoration: nothing on the chat path ever
// creates outputs/<taskID>. The only two MkdirAll calls for that directory sit
// in the DAG scheduler (core/scheduler.go persistGraph and the decision
// finalizer), which a chat turn never reaches — so execute_code handed the OS a
// non-existent cwd while write_file in the very same turn succeeded because it
// self-heals its parent directory. See docs/audit/unwired-code-register.md §O11.
func execCwdFor(validator *SafePathValidator, taskDir string) (string, error) {
	cwd := taskDir
	if validator != nil && validator.SessionRoot != "" {
		cwd = validator.SessionRoot
	}
	if cwd == "" {
		return "", nil
	}
	if err := os.MkdirAll(cwd, 0755); err != nil {
		return "", fmt.Errorf("failed to create execution directory %s: %v", cwd, err)
	}
	return cwd, nil
}

// readFileLineRange handles the optional start_line/end_line arguments of
// read_file. handled=false means no range was requested.
func readFileLineRange(args map[string]any, data []byte) (out string, handled bool) {
	startLine, _ := args["start_line"].(float64)
	endLine, _ := args["end_line"].(float64)
	if startLine <= 0 && endLine <= 0 {
		return "", false
	}
	lines := strings.Split(string(data), "\n")
	s := int(startLine)
	if s < 1 {
		s = 1
	}
	e := int(endLine)
	if e <= 0 || e > len(lines) {
		e = len(lines)
	}
	if s > len(lines) {
		return fmt.Sprintf("[Line %d is beyond file end (total %d lines)]", s, len(lines)), true
	}
	selected := strings.Join(lines[s-1:e], "\n")
	return fmt.Sprintf("[Lines %d-%d of %d]\n%s", s, e, len(lines), selected), true
}

func safeJoin(base, rel string) (string, error) {
	cleaned := filepath.Clean(rel)
	if strings.HasPrefix(cleaned, "..") || filepath.IsAbs(cleaned) || strings.HasPrefix(cleaned, string(filepath.Separator)) || strings.Contains(rel, ":") {
		return "", fmt.Errorf("path traversal detected: %s", rel)
	}
	full := filepath.Join(base, cleaned)
	absBase, _ := filepath.Abs(base)
	absFull, _ := filepath.Abs(full)
	if !strings.HasPrefix(absFull, absBase) {
		return "", fmt.Errorf("path escapes task directory: %s", rel)
	}
	return full, nil
}

var langCommands = map[string][]string{
	"python": {"python3", "python"},
	"node":   {"node"},
	"bun":    {"bun"},
	"lua":    {"lua"},
}

func executeCode(ctx context.Context, code, lang, cwd string) (map[string]any, error) {
	// Embedded tier: js/lua run in-process (goja / gopher-lua), zero host
	// runtime needed. When no sandbox provider is configured, embedded
	// languages bypass the langCommands table and execute directly.
	if sandboxProvider == nil && jit.IsEmbeddedLang(lang) {
		return executeEmbedded(ctx, code, lang)
	}

	candidates, ok := langCommands[lang]
	if !ok {
		return nil, fmt.Errorf("unsupported language: %s (supported: python, node, bun, lua, js)", lang)
	}

	// Defect 8 fix (harness-bench report §3.8, 2026-10-28):
	// Record start time so we can detect file changes when stdout is empty.
	// Without this, exit_code=0 + empty stdout is a silent success the model
	// can't observe → it loops ("did it work? run it again") until max_turns.
	startTime := time.Now()

	// M3 (2026-10-25): if a SandboxProvider is configured (non-local mode),
	// route through it for OS-level isolation (bwrap/docker). Default = nil = raw
	// exec + ApplySandbox (backward-compatible). See TRIAL_SKILL_INSTANT_USE_DESIGN §4.
	if sandboxProvider != nil {
		result, err := sandboxProvider.Execute(ctx, sandbox.ExecRequest{
			Script:   code,
			Language: lang,
			Timeout:  30 * time.Second,
			Dir:      cwd, // pass working directory to sandbox (defect 5 fix)
		})
		if err != nil {
			return nil, fmt.Errorf("sandbox execution failed: %v", err)
		}
		resp := map[string]any{
			"stdout":    result.Stdout,
			"stderr":    result.Stderr,
			"exit_code": result.ExitCode,
		}
		// Defect 8: add side-effect summary for silent success.
		addSilentSuccessSummary(resp, cwd, startTime)
		return resp, nil
	}

	var cmd *exec.Cmd
	// audit H11: derive from caller's ctx so code execution cancels on shutdown
	execCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	var resolvedPath string
	for _, c := range candidates {
		if path, err := exec.LookPath(c); err == nil {
			resolvedPath = path
			break
		}
	}
	if resolvedPath == "" {
		return nil, fmt.Errorf("%s runtime not found on PATH", lang)
	}

	// Command guard: inspect code before execution (closes bypass path 1 —
	// execute_code was previously completely unguarded). The context matters: the
	// destructive-command guard reads the user's per-turn authorization from it.
	guard := CheckAllCtx(ctx, resolvedPath, []string{"-c", code}, code)
	if guard.Block {
		return nil, fmt.Errorf("blocked by command guard: %s", guard.Message)
	}
	if guard.RewrittenBody != "" {
		code = guard.RewrittenBody
	}

	cmd = exec.CommandContext(execCtx, resolvedPath, "-c", code)

	// Set working directory so the model can use relative paths.
	if cwd != "" {
		cmd.Dir = cwd
	}

	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	// audit C1: apply sandbox constraints (memory/CPU limits) to prevent
	// runaway code from consuming host resources. Uses the same Job Object
	// mechanism as JITSession and MCPConnectionManager.
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("failed to start execution: %v", err)
	}

	var sandboxCleanup func()
	if cleanup, sbErr := client.ApplySandbox(cmd.Process.Pid, client.DefaultSandboxConstraints); sbErr != nil {
		fmt.Fprintf(os.Stderr, "[execute_code] WARNING: sandbox setup failed for pid=%d: %v\n", cmd.Process.Pid, sbErr)
	} else {
		sandboxCleanup = cleanup
	}

	err := cmd.Wait()
	if sandboxCleanup != nil {
		sandboxCleanup()
	}

	// #17 (eval §8.35): On success (exit_code == 0), return only stdout/stderr
	// — omit exit_code/error so the model doesn't treat exit_code:0 as a domain
	// success signal. On failure, include the full wrapper for diagnosis.
	if cmd.ProcessState.ExitCode() == 0 {
		// #2 (eval §8.31): Observable classification for "false success" —
		// execute_code exits 0 but only produces stdout (print), with no
		// domain side-effect. Pure metric, zero behavior change. An arm can
		// compare `execute_code_print_only` / `execute_code_success` ratio
		// against reward to validate the "false success" hypothesis.
		observability.GetGlobalMetrics().Inc("orchestrator.calls.execute_code_success", 1)
		if stdout.Len() > 0 && stderr.Len() == 0 {
			observability.GetGlobalMetrics().Inc("orchestrator.calls.execute_code_print_only", 1)
		}
		// Output bounding: guard against oversized stdout/stderr hitting LLM context.
		// Mirrors SummarizeOutput in tools_command.go — AdaptiveOutputResult applies
		// Head+Tail truncation + Error Keyword Extraction + workspace dump for large outputs.
		gatedStdout := string(skeleton.AdaptiveOutputResult([]byte(stdout.String()), "execute_code", "orchestrator"))
		gatedStderr := string(skeleton.AdaptiveOutputResult([]byte(stderr.String()), "execute_code", "orchestrator"))
		resp := map[string]any{
			"stdout": gatedStdout,
			"stderr": gatedStderr,
		}
		// Defect 8: add side-effect summary for silent success.
		addSilentSuccessSummary(resp, cwd, startTime)
		return resp, nil
	}
	return map[string]any{
		"stdout":    string(skeleton.AdaptiveOutputResult([]byte(stdout.String()), "execute_code", "orchestrator")),
		"stderr":    string(skeleton.AdaptiveOutputResult([]byte(stderr.String()), "execute_code", "orchestrator")),
		"exit_code": cmd.ProcessState.ExitCode(),
		"error":     errToString(err),
	}, nil
}

func errToString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// executeEmbedded runs js/lua code via the in-process embedded engines
// (goja for JS, gopher-lua for Lua). No host runtime required.
func executeEmbedded(ctx context.Context, code, lang string) (map[string]any, error) {
	if err := jit.PreflightCheck(lang, code); err != nil {
		return nil, fmt.Errorf("embedded preflight: %v", err)
	}
	execCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	result, err := jit.EmbeddedRunner(execCtx, lang, code)
	resp := map[string]any{
		"stdout": result.Stdout,
		"stderr": result.Stderr,
	}
	if err != nil {
		resp["exit_code"] = -1
		resp["error"] = err.Error()
	} else {
		resp["exit_code"] = 0
	}
	return resp, nil
}

// allowedDirsStr returns a human-readable string listing the directories
// the model is allowed to access, for inclusion in error messages.
// Defect 9 fix (harness-bench report §3.9, 2026-10-28): error messages
// said "outside allowed directories" without naming which directories
// ARE allowed, leaving the model to guess.
func allowedDirsStr(validator *SafePathValidator, taskDir string) string {
	if validator == nil {
		return taskDir
	}
	dirs := []string{taskDir}
	if validator.SessionRoot != "" {
		dirs = append(dirs, validator.SessionRoot)
	}
	return strings.Join(dirs, ", ")
}

// addSilentSuccessSummary addresses harness-bench defect 8 (2026-10-28):
// when execute_code succeeds (exit_code=0) but produces no stdout, the model
// cannot observe whether anything happened → it loops ("run it again") until
// max_turns. This function scans the working directory for files modified
// after the script started and includes them in the response. If no changes
// are found, a hint is added suggesting print() statements.
//
// Status: the 041 hypothesis (38/41 wasted calls cut) was never measured, and
// 029 does not support it. Measured on 029 (2026-11-05, DELEGATION_ARTIFACT_
// DELIVERY_REMEDIATION.md §33): the delegated agent received this exact
// "4 file(s) were modified. Use read_file to verify their contents." payload
// 25 times in one run — byte-identical apart from the timestamp — and answered
// every one of them by re-running the whole pipeline, which rewrites the same
// four files and produces the same payload again. The hint names a tool the
// model does not use; it verifies by re-running. Read and write are the same
// action here, so verification cannot terminate.
//
// What the payload cannot do is distinguish rewrite #3 from rewrite #25. Any
// change to it has to give the model something that changes between attempts,
// otherwise the response stays a fixed point (→200).
func addSilentSuccessSummary(resp map[string]any, cwd string, startTime time.Time) {
	stdout, _ := resp["stdout"].(string)
	if stdout != "" {
		return // Has output — model can observe success directly.
	}
	if cwd == "" {
		// No working directory to scan. Add a generic hint.
		resp["hint"] = "Script completed successfully but produced no output. Consider adding print() statements to observe results."
		return
	}

	// Scan cwd (non-recursive, top-level only) for files modified after startTime.
	// Lightweight: os.ReadDir + os.Stat, limited to 20 files.
	entries, err := os.ReadDir(cwd)
	if err != nil {
		resp["hint"] = "Script completed successfully but produced no output. Consider adding print() statements to observe results."
		return
	}

	var modified []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if info.ModTime().After(startTime) {
			modified = append(modified, entry.Name())
			if len(modified) >= 20 {
				break
			}
		}
	}

	if len(modified) > 0 {
		resp["files_modified"] = modified
		resp["hint"] = fmt.Sprintf("Script completed with no stdout but %d file(s) were modified. Use read_file to verify their contents.", len(modified))
	} else {
		resp["hint"] = "Script completed successfully but produced no output and no file changes were detected. Consider adding print() statements to observe results."
	}
}
