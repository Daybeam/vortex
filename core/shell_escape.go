package core

import "strings"

// Escaping for cmd.exe payloads.
//
// The problem this exists for: `orchestrator_run_command` documents args as a JSON array
// of ARGUMENTS, but `cmd /c <payload>` is not argv — everything after /c is a command line
// that cmd parses itself. So `["/c", "echo A|B"]` runs `echo A` piped into a command named
// `B` and reports "'B' is not recognized", and `["/c","type x & del y"]` would run both.
// Silent interpretation of an argument is a correctness bug and an injection surface.
//
// Only cmd has this problem among the shells here: for bash/sh `-c` and PowerShell
// `-Command`, the payload IS a script by definition, so a `|` in it is meant. Which is
// also why this must not be applied blindly from the executor — it is the caller-facing
// MCP layer that promises argv semantics, and it is there that the escaping belongs.

// cmdSpecialChars are the characters cmd.exe treats as syntax. `"` is deliberately
// excluded: Go's os/exec already quotes an argument containing spaces or quotes, and
// escaping a quote here would produce `^"` inside that quoting, which cmd reads as a
// literal caret plus a quote.
const cmdSpecialChars = "&|<>^()"

// EscapeCmdPayload makes cmd.exe treat s as literal text rather than syntax.
//
// Prefixing each special character with `^` is the documented escape. It survives Go's own
// argument quoting — verified for both `echo A^|B` and `echo A^|B C` (the latter being the
// form where os/exec wraps the whole payload in quotes).
//
// What it does NOT do: `%VAR%` is expanded by cmd even inside quotes, and `!var!` under
// delayed expansion. Escaping `%` as `^%` works outside quotes but not inside them, so
// instead of half-handling it this function leaves `%` alone and the caller is told to use
// a script file when the payload needs variable expansion. A rule that works in some
// positions is worse than a documented gap.
func EscapeCmdPayload(s string) string {
	if s == "" {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 8)
	for _, r := range s {
		if strings.ContainsRune(cmdSpecialChars, r) {
			b.WriteByte('^')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// CmdPayloadNeedsEscaping reports whether s contains cmd syntax, for logging and for the
// tool's "I changed what you sent" note. Kept separate so the check and the transform
// cannot disagree about which characters count.
func CmdPayloadNeedsEscaping(s string) bool {
	return strings.ContainsAny(s, cmdSpecialChars)
}
