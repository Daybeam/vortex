package chat

import (
	"strings"

	"github.com/daybeam/vortex/core"
)

// Rendering of standing constraints (§P4 of
// CHAT_LONG_CONTEXT_SEGMENTS_AND_FIDELITY.md).
//
// Two halves live in two places, on purpose:
//   - ANNOTATION (prose → ConstraintSpec) is core.AnnotateConstraint, because the spec
//     type and the matcher are core's and a second annotator here would drift from them;
//   - RENDERING is here, because the turn tail is a chat concern.
//
// The reminder is rendered EVERY turn rather than retrieved. That is the whole point:
// "do not use git checkout" stored as an ordinary turn is only recalled when the current
// query resembles it, and an agent about to run `git checkout` is not asking a question
// that resembles that sentence.

// constraintReminder renders pinned constraints as the tail block the model reads before
// planning. Empty when there is nothing to say.
//
// scope is the turn's own place (session id + working root). A workspace-scoped rule is
// rendered only where it applies (§P4c): showing repo A's rule while the user works in
// repo B is the opposite of the "这个仓库可以、那个不行" the scope exists for — the model
// would follow a rule that the guard will not even enforce there.
func constraintReminder(items []core.MemoryItem, scope core.ConstraintScopeContext) string {
	var lines []string
	for _, it := range items {
		if it.Constraint == nil {
			continue
		}
		if !core.ConstraintAppliesTo(*it.Constraint, scope) {
			continue
		}
		lines = append(lines, renderConstraint(*it.Constraint))
	}
	if len(lines) == 0 {
		return ""
	}
	return "\n\n## Standing constraints (stated earlier in this conversation)\n" +
		strings.Join(lines, "\n") + "\n"
}

// renderConstraint turns one spec into the line the model reads.
//
// The kind is spelled out because the model's obligation differs: a deny is "do not",
// a require is "must", a process rule is about how to work, and a style rule is about
// output. Flattening them into one "constraints" list would lose exactly the distinction
// that makes them actionable.
func renderConstraint(spec core.ConstraintSpec) string {
	quote := strings.TrimSpace(strings.ReplaceAll(spec.Quote, "\n", " "))
	if len(quote) > 200 {
		quote = quote[:200] + "…"
	}
	switch spec.Kind {
	case core.ConstraintActionDeny:
		if spec.Pattern != "" {
			return "- MUST NOT: " + displayPattern(spec.Pattern) + " — \"" + quote + "\""
		}
		return "- MUST NOT: " + quote
	case core.ConstraintActionRequire:
		if spec.Pattern != "" {
			return "- MUST: " + displayPattern(spec.Pattern) + " — \"" + quote + "\""
		}
		return "- MUST: " + quote
	case core.ConstraintStyle:
		return "- STYLE: " + quote
	default: // process
		return "- PROCESS: " + quote
	}
}

func displayPattern(p string) string {
	if after, found := strings.CutPrefix(p, "execute_code:"); found {
		if after == "" {
			return "all shell/exec calls"
		}
		return "`" + after + "`"
	}
	return p
}
