package core

import (
	"context"
	"log/slog"
	"path/filepath"
	"strings"
)

// ─── Pager-immune environment ──────────────────────────────────────────────

// pagerEnvVars are injected into every spawned process by default.
// This prevents pager tools (less, more, git log, systemctl status)
// from blocking on TTY input when stdout is a pipe.
var pagerEnvVars = []string{
	"GIT_PAGER=cat",
	"PAGER=cat",
	"SYSTEMD_PAGER=cat",
	"MANPAGER=cat",
	"LESS=-F", // -F: quit if output fits on screen
}

// ─── TUI command blocklist ─────────────────────────────────────────────────

// blockedInteractiveCommands lists tools that require a real TTY and
// will always hang in a pipe-based executor.
var blockedInteractiveCommands = map[string]string{
	"vim":    "vim is interactive. Use read_file/write_file/patch instead.",
	"vi":     "vi is interactive. Use read_file/write_file/patch instead.",
	"nvim":   "nvim is interactive. Use read_file/write_file/patch instead.",
	"nano":   "nano is interactive. Use read_file/write_file/patch instead.",
	"emacs":  "emacs is interactive. Use read_file/write_file/patch instead.",
	"top":    "top is interactive. Use 'top -b -n 1' for batch output.",
	"htop":   "htop is interactive. Use 'ps aux' for a static snapshot.",
	"btop":   "btop is interactive. Use 'ps aux' for a static snapshot.",
	"less":   "less is interactive. Use read_file or cat with head/tail.",
	"more":   "more is interactive. Use read_file or cat with head/tail.",
	"screen": "screen is interactive. Use terminal(background=true) for PTY mode.",
	"tmux":   "tmux is interactive. Use terminal(background=true) for PTY mode.",
	"telnet": "telnet is interactive. Use curl/wget for HTTP or a PTY session.",
	"ssh":    "ssh without -n can block on stdin. Add '-n' or use --no-pager.",
	"watch":  "watch is interactive. Use the command directly or in a loop.",
	"cowsay": "cowsay waits for input. Pipe input or use 'echo hi | cowsay'.",
}

// ─── Git auto-rewrite ──────────────────────────────────────────────────────

// gitSubcommandsThatPage are git subcommands that commonly invoke a pager.
var gitSubcommandsThatPage = map[string]bool{
	"log": true, "diff": true, "show": true, "blame": true,
	"grep": true, "shortlog": true, "reflog": true, "cherry": true,
}

// ─── Guard result & interface ──────────────────────────────────────────────

// CommandGuardResult holds the outcome of a pre-execution safety check.
type CommandGuardResult struct {
	// Block means the command was rejected. Message describes why.
	Block   bool
	Message string

	// RewrittenCommand and RewrittenArgs are the (possibly rewritten)
	// versions the caller should actually execute. If Block is false
	// and these are empty, use the originals.
	RewrittenCommand string
	RewrittenArgs    []string

	// RewrittenBody is the rewritten script body (for RunViaTempScript
	// and execute_code paths where the body is inspected).
	RewrittenBody string
}

// CommandGuard is a pre-execution safety check. Implementations may be
// builtin (TUI blocklist, git pager) or user-supplied (external script).
type CommandGuard interface {
	Name() string
	Check(command string, args []string, body string) CommandGuardResult
}

// ContextGuard is a CommandGuard that needs request-scoped information.
//
// Added for the destructive-command guard, which must know whether the user authorized
// this particular turn: a refusal the user explicitly lifted has to be liftable, and
// that cannot be read from (command, args, body). Kept as a separate optional interface
// rather than a fourth parameter on Check so that user-supplied guards — including the
// script-based ones in config.CommandGuards — keep compiling unchanged.
type ContextGuard interface {
	CommandGuard
	CheckContext(ctx context.Context, command string, args []string, body string) CommandGuardResult
}

// ─── Registry & chain ──────────────────────────────────────────────────────

var commandGuards []CommandGuard

// RegisterCommandGuard adds a guard to the chain. Guards are executed in
// registration order; the first Block result wins (fail-closed).
func RegisterCommandGuard(g CommandGuard) {
	commandGuards = append(commandGuards, g)
}

// RegisterOrReplaceCommandGuard installs g, replacing any guard with the same Name.
//
// For guards bound to a resource rather than to configuration: the constraint guard holds
// the archive, and wiring happens wherever the archive is created — which in tests is
// more than once. Appending would leave stale guards pointing at an old archive.
func RegisterOrReplaceCommandGuard(g CommandGuard) {
	for i, existing := range commandGuards {
		if existing.Name() == g.Name() {
			commandGuards[i] = g
			return
		}
	}
	commandGuards = append(commandGuards, g)
}

// resetCommandGuards clears the guard chain. For testing only.
func resetCommandGuards() {
	commandGuards = nil
}

// CheckAll runs the guard chain without request context. Prefer CheckAllCtx on paths
// that have one — a context-aware guard cannot see per-turn state through this.
func CheckAll(command string, args []string, body string) CommandGuardResult {
	return CheckAllCtx(context.Background(), command, args, body)
}

// CheckAllCtx runs every registered guard in sequence, passing the request context to
// guards that implement ContextGuard. Rewrite accumulates: later guards see earlier
// rewrites. First Block wins (fail-closed).
func CheckAllCtx(ctx context.Context, command string, args []string, body string) CommandGuardResult {
	if ctx == nil {
		ctx = context.Background()
	}
	result := CommandGuardResult{}
	for _, g := range commandGuards {
		var r CommandGuardResult
		if cg, ok := g.(ContextGuard); ok {
			r = cg.CheckContext(ctx, command, args, body)
		} else {
			r = g.Check(command, args, body)
		}
		if r.Block {
			slog.Info("command_guard",
				"guard", g.Name(),
				"command", command,
				"blocked", true,
				"message", r.Message,
			)
			return r
		}
		if r.RewrittenCommand != "" {
			command = r.RewrittenCommand
			result.RewrittenCommand = command
		}
		if r.RewrittenArgs != nil {
			args = r.RewrittenArgs
			result.RewrittenArgs = args
		}
		if r.RewrittenBody != "" {
			body = r.RewrittenBody
			result.RewrittenBody = body
		}
		slog.Info("command_guard",
			"guard", g.Name(),
			"command", command,
			"blocked", false,
		)
	}
	return result
}

// ─── Builtin guards ────────────────────────────────────────────────────────

// BuiltinTuiGuard blocks interactive TUI commands and resolves Windows
// bash paths. It migrates the TUI blocklist from the legacy CheckCommand.
type BuiltinTuiGuard struct{}

func (BuiltinTuiGuard) Name() string { return "builtin-tui" }

func (BuiltinTuiGuard) Check(command string, args []string, body string) CommandGuardResult {
	resolved := resolveWindowsBash(command)
	cmdName := strings.ToLower(filepath.Base(resolved))
	cmdName = strings.TrimSuffix(cmdName, ".exe")

	if reason, blocked := blockedInteractiveCommands[cmdName]; blocked {
		return CommandGuardResult{Block: true, Message: reason}
	}

	if resolved != command {
		return CommandGuardResult{RewrittenCommand: resolved}
	}
	return CommandGuardResult{}
}

// BuiltinGitPagerGuard auto-injects --no-pager for git subcommands that
// commonly invoke a pager. Migrates the git rewrite from legacy CheckCommand.
type BuiltinGitPagerGuard struct{}

func (BuiltinGitPagerGuard) Name() string { return "builtin-git-pager" }

func (BuiltinGitPagerGuard) Check(command string, args []string, body string) CommandGuardResult {
	cmdName := strings.ToLower(filepath.Base(command))
	cmdName = strings.TrimSuffix(cmdName, ".exe")

	if cmdName != "git" || len(args) == 0 {
		return CommandGuardResult{}
	}
	for _, a := range args {
		if a == "--no-pager" {
			return CommandGuardResult{}
		}
	}
	if !gitSubcommandsThatPage[args[0]] {
		return CommandGuardResult{}
	}
	newArgs := make([]string, 0, len(args)+1)
	newArgs = append(newArgs, "--no-pager")
	newArgs = append(newArgs, args...)
	return CommandGuardResult{RewrittenArgs: newArgs}
}

// ─── Backward-compat wrapper ───────────────────────────────────────────────

// CheckCommand runs the full guard pipeline. Deprecated: use CheckAll
// which also accepts a body parameter for script inspection.
// Kept for backward compatibility with existing call sites and tests.
func CheckCommand(command string, args []string) CommandGuardResult {
	return CheckAll(command, args, "")
}

// ─── Initialization ────────────────────────────────────────────────────────

func init() {
	RegisterCommandGuard(BuiltinTuiGuard{})
	RegisterCommandGuard(BuiltinGitPagerGuard{})
	// Placed last so a rewrite from an earlier guard is already applied: the
	// destructive rules should judge what will actually run.
	RegisterCommandGuard(BuiltinDestructiveCommandGuard{})
}

// ─── Pager env helper ──────────────────────────────────────────────────────

// PagerEnv returns the slice of environment variable strings that
// should be appended to os.Environ() when spawning a subprocess.
func PagerEnv() []string {
	out := make([]string, len(pagerEnvVars))
	copy(out, pagerEnvVars)
	return out
}
