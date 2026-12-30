package core

import (
	"context"
	"log"
	"os"
	"regexp"
	"strings"
)

// Destructive-command guard.
//
// This is the half of "do not run that" that can actually be enforced. A constraint
// learned from a conversation (§P4) is a heuristic about intent, so blocking on it
// would strand the agent on a misread; these rules are the opposite — they name
// commands that destroy work regardless of what anyone meant, so refusing them needs
// no interpretation of the user.
//
// The hard part is not the pattern list, it is not firing on a MENTION. Writing
// documentation about `git reset --hard`, or a test that asserts the guard catches it,
// contains the exact text and must not be blocked. So a match only counts at a command
// position: start of line (or after ; && || | ( ), optionally behind sudo/env, and not
// preceded by a quote or backtick. That deliberately misses the aliased case
// (`sh -c "…"`, a Python subprocess string) — a miss costs protection on one path, a
// false positive blocks legitimate work, and the second is worse.

// DestructiveGuardMode decides what the enforcement point does.
type DestructiveGuardMode string

const (
	// DestructiveGuardBlock refuses the call (default).
	DestructiveGuardBlock DestructiveGuardMode = "block"
	// DestructiveGuardWarn lets the call through and records that it was destructive.
	DestructiveGuardWarn DestructiveGuardMode = "warn"
	// DestructiveGuardOff disables the check.
	DestructiveGuardOff DestructiveGuardMode = "off"
)

// DestructiveGuardModeFromEnv reads VORTEX_CHAT_DESTRUCTIVE_GUARD.
//
// Env rather than config for the same reason CompletionContractModeFromEnv is: the
// harness has no registry handle, and a guard that cannot be switched off in an
// incident is a guard that gets ripped out instead of tuned.
func DestructiveGuardModeFromEnv() DestructiveGuardMode {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("VORTEX_CHAT_DESTRUCTIVE_GUARD"))) {
	case "off", "0", "false":
		return DestructiveGuardOff
	case "warn", "warning":
		return DestructiveGuardWarn
	default:
		return DestructiveGuardBlock
	}
}

// destructiveRule is one pattern plus the advice handed back to the model.
//
// The advice matters as much as the refusal: a blocked call that does not say what to
// do instead produces a retry loop, which is how a guard turns into an outage.
type destructiveRule struct {
	name   string
	re     *regexp.Regexp
	advice string
}

// commandPosition is the prefix every rule requires: start of line or a shell
// separator, optionally after a privilege/env wrapper.
const commandPosition = `(?m)(?:^|[;&|(]\s*)(?:sudo\s+|env\s+\S+\s+)*`

// destructiveRules are deliberately few and unambiguous.
//
// Excluded on purpose, with the reason: `git checkout <file>`, `git restore <file>` and
// `git branch -D` are recoverable or non-destructive in the common case; `rm -r` without
// `-f` prompts; `git push` without force does not rewrite history. A rule that fires on
// ordinary work is worse than a rule that is missing.
var destructiveRules = []destructiveRule{
	{
		name:   "git reset --hard",
		re:     regexp.MustCompile(commandPosition + `git\s+reset\s+(?:[^\n]*\s)?--hard`),
		advice: "use `git stash` (keeps the changes) or `git reset --keep` / `git reset --soft` instead",
	},
	{
		name:   "git clean -f",
		re:     regexp.MustCompile(commandPosition + `git\s+clean\s+(?:-[a-zA-Z]*f[a-zA-Z]*\s*)+`),
		advice: "run `git clean -n` (dry run) and delete the specific paths instead",
	},
	{
		name:   "git checkout -- / .",
		re:     regexp.MustCompile(commandPosition + `git\s+checkout\s+(?:--\s+\S+|\.\s*$)`),
		advice: "use `git stash` to keep the work, or `git restore -p` to discard selectively",
	},
	{
		name:   "git push --force",
		re:     regexp.MustCompile(commandPosition + `git\s+push\s+(?:[^\n]*\s)?(?:-f\b|--force\b)`),
		advice: "use `git push --force-with-lease`, which refuses to overwrite someone else's commits",
	},
	{
		name:   "rm -rf",
		re:     regexp.MustCompile(commandPosition + `rm\s+(?:-[a-zA-Z]*r[a-zA-Z]*\s*)*(?:-[a-zA-Z]*f[a-zA-Z]*\s*)+|` + commandPosition + `rm\s+-[a-zA-Z]*f[a-zA-Z]*r[a-zA-Z]*\s+\S+`),
		advice: "delete the specific paths, or move them aside (mv to a temp dir) so the change is reviewable",
	},
	{
		name:   "dd writing to a device",
		re:     regexp.MustCompile(commandPosition + `dd\s+[^\n]*of=/dev/`),
		advice: "this overwrites a raw device; confirm the target explicitly before running it",
	},
	{
		name:   "mkfs",
		re:     regexp.MustCompile(commandPosition + `mkfs(?:\.\w+)?\s+/dev/`),
		advice: "formatting a device erases it; do not do this from an agent turn",
	},
}

// Deliberately NOT covered in this version, with the reason: SQL destruction
// (`DROP TABLE`, `TRUNCATE`). SQL is normally passed as a quoted argument
// (`psql -c '...'`), so the quote heuristic that keeps this guard from firing on
// documentation cannot tell an invocation from a discussion — the same quote is the
// delimiter in one case and a quotation in the other. Covering it needs a real
// tokenizer, and a guard with a false-positive rate is one that gets switched off.

// DestructiveMatch reports whether code would run a command that destroys work, and
// which rule fired.
//
// Empty code is never destructive, and a match inside a quoted or backticked span is
// treated as a mention rather than an invocation (see the package comment).
func DestructiveMatch(code string) (rule, advice string, found bool) {
	if strings.TrimSpace(code) == "" {
		return "", "", false
	}
	for _, r := range destructiveRules {
		loc := r.re.FindStringIndex(code)
		if loc == nil {
			continue
		}
		if inQuotedSpan(code, loc[0]) {
			continue
		}
		return r.name, r.advice, true
	}
	return "", "", false
}

// inQuotedSpan reports whether pos sits inside a quoted or backticked span, or after a
// comment marker on its line.
//
// A crude scan, and enough for its purpose: text that quotes a command is discussing it,
// not running it. Escaped quotes are not modelled — the cost is a missed block on
// pathological input, which is the direction this guard already accepts.
func inQuotedSpan(code string, pos int) bool {
	lineStart := strings.LastIndexByte(code[:pos], '\n') + 1
	line := code[lineStart:pos]
	// A trailing comment marker before the match means the command is commented out.
	if i := strings.Index(line, "#"); i >= 0 {
		return true
	}
	var inSingle, inDouble, inBack bool
	for _, c := range line {
		switch c {
		case '\'':
			if !inDouble && !inBack {
				inSingle = !inSingle
			}
		case '"':
			if !inSingle && !inBack {
				inDouble = !inDouble
			}
		case '`':
			if !inSingle && !inDouble {
				inBack = !inBack
			}
		}
	}
	return inSingle || inDouble || inBack
}

// userAuthorizers are how a USER lifts a guard for one turn.
//
// One list, shared by both guards: "the user said do it" is the same act whether it
// lifts the destructive rules or an instruction they gave last week. Deliberately
// phrased as consent rather than as permission-seeking — a model cannot produce these
// by accident while planning, and that is the point: the switch must be reachable by the
// user, not by the thing being constrained.
var userAuthorizers = []*regexp.Regexp{
	regexp.MustCompile(`允许执行|允许该操作|允许破坏|我授权|确认执行|这次可以|这次允许|破例`),
	regexp.MustCompile(`(?i)\ballow destructive|\bapprove destructive|dangerously allow|allow this time|make an exception`),
}

// UserConsentStated reports whether the user's own message lifts the guards.
func UserConsentStated(query string) bool {
	if strings.TrimSpace(query) == "" {
		return false
	}
	for _, re := range userAuthorizers {
		if re.MatchString(query) {
			return true
		}
	}
	return false
}

// BuiltinDestructiveCommandGuard is the guard-chain member for destructive commands.
//
// It lives in the chain, not in the chat tool dispatcher, because that chain is the
// product's one pre-execution seam: execute_code, the controlled executor and the
// temp-script path all run through it, and operators can add their own rules to it as
// script guards (config.CommandGuards, COMMAND_GUARD_PLUGIN_DESIGN.md). A second,
// chat-only check would have meant two places to keep in sync and one of them silent
// about the task path.
//
// It implements ContextGuard because the user's authorization for THIS turn is the one
// thing that lifts it, and that is request-scoped.
type BuiltinDestructiveCommandGuard struct{}

func (BuiltinDestructiveCommandGuard) Name() string { return "builtin-destructive-command" }

// Check satisfies CommandGuard; without a request context no turn-level consent can
// exist, so it behaves as an unauthorized call.
func (g BuiltinDestructiveCommandGuard) Check(command string, args []string, body string) CommandGuardResult {
	return g.CheckContext(context.Background(), command, args, body)
}

// CheckContext inspects the command and the script body.
//
// Both are checked because the two execution shapes differ: an execute_code body is the
// script, while a controlled-executor call is command+args. Joining them keeps one
// matcher; the classifier only fires at command positions, so a harmless prefix cannot
// turn a mention into a match.
func (g BuiltinDestructiveCommandGuard) CheckContext(ctx context.Context, command string, args []string, body string) CommandGuardResult {
	mode := DestructiveGuardModeFromEnv()
	if mode == DestructiveGuardOff {
		return CommandGuardResult{}
	}
	text := body
	if text == "" {
		text = command + " " + strings.Join(args, " ")
		// A shell wrapper carries its script as an argument (`bash -c "<script>"`,
		// `cmd /c`, `powershell -Command`). Prepending it on its own line puts it at a
		// command position, which is exactly where the matcher looks — otherwise
		// "-c git push --force" hides the command behind the flag and never matches.
		for i, a := range args {
			if (a == "-c" || a == "/c" || a == "-Command") && i+1 < len(args) {
				text += "\n" + args[i+1]
				break
			}
		}
	}
	rule, advice, found := DestructiveMatch(text)
	if !found {
		return CommandGuardResult{}
	}
	if mode == DestructiveGuardWarn {
		log.Printf("[destructive-guard] WARN rule=%q authorized=%v (allowed, mode=warn)",
			rule, userConsentFrom(ctx))
		return CommandGuardResult{}
	}
	if userConsentFrom(ctx) {
		log.Printf("[destructive-guard] rule=%q allowed by user authorization in this turn", rule)
		return CommandGuardResult{}
	}
	log.Printf("[destructive-guard] BLOCKED rule=%q", rule)
	return CommandGuardResult{Block: true, Message: DestructiveGuardMessage(rule, advice)}
}

// userConsentKey carries the user's authorization for one turn.
type userConsentKey struct{}

// WithUserConsent marks a request context as "the user asked for this".
//
// Set by the chat run from the user's own message (prepareRun) — never by the model:
// a model that can lift its own constraint is not constrained.
func WithUserConsent(ctx context.Context, allowed bool) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, userConsentKey{}, allowed)
}

func userConsentFrom(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(userConsentKey{}).(bool)
	return v
}

// DestructiveGuardMessage renders the refusal the model sees.
//
// It says what was refused, why it is not negotiable, and what to do instead, then the
// one thing that lifts it — an explicit authorization in the user's own message. Without
// that last line a legitimately-requested cleanup deadlocks: the model cannot proceed
// and cannot ask convincingly, because it does not know the switch exists.
func DestructiveGuardMessage(rule, advice string) string {
	return "Not executed: `" + rule + "` destroys work and is blocked by the destructive-command guard. " +
		"Instead: " + advice + ". " +
		"If the user has explicitly asked for this in their message (e.g. \"allow destructive commands\"), " +
		"re-send the call in that same turn; otherwise explain the alternative to them first."
}
