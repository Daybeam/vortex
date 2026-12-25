package core

import (
	"context"
	"log"
	"strings"
)

// ConstraintGuard enforces annotated behavioural instructions (§P4) inside the existing
// command-guard chain.
//
// Why the chain and not the chat dispatcher: the chain is the product's single
// pre-execution seam (execute_code, controlled executor, temp scripts) and is already
// user-extensible through config.CommandGuards scripts. A second check in chat would be
// a second thing to keep in sync and would say nothing about the task path.
//
// Why it is a ContextGuard: an instruction holds in a SCOPE — this conversation, or this
// workspace root — and that is request-scoped ("this repo, not that one" can only be
// answered at action time).
type ConstraintGuard struct {
	// Archive is read, never written, by this guard.
	Archive *ContextArchive
}

// NewConstraintGuard wires the guard to the archive it reads specs from.
func NewConstraintGuard(archive *ContextArchive) *ConstraintGuard {
	return &ConstraintGuard{Archive: archive}
}

func (g *ConstraintGuard) Name() string { return "builtin-constraint" }

// Check satisfies CommandGuard. Without a request context there is no session or
// workspace to evaluate a scope against, so nothing is enforced.
func (g *ConstraintGuard) Check(command string, args []string, body string) CommandGuardResult {
	return CommandGuardResult{}
}

type constraintScopeKey struct{}

// ConstraintScopeContext is what the guard needs to know about where the call happens.
type ConstraintScopeContext struct {
	// SessionTaskID is the archived task id of the conversation ("chat_<session>").
	SessionTaskID string
	// WorkspaceRoot is the root the call runs against, for workspace-scoped specs.
	WorkspaceRoot string
}

// WithConstraintScope publishes the scope for the current call.
//
// Set by the chat tool dispatcher, which is the only layer that knows both values. A
// call that does not publish a scope is not governed by session- or workspace-scoped
// instructions — which is the correct default: an unscoped call is by definition not in
// the conversation that made the rule.
func WithConstraintScope(ctx context.Context, scope ConstraintScopeContext) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, constraintScopeKey{}, scope)
}

func constraintScopeFrom(ctx context.Context) ConstraintScopeContext {
	if ctx == nil {
		return ConstraintScopeContext{}
	}
	scope, _ := ctx.Value(constraintScopeKey{}).(ConstraintScopeContext)
	return scope
}

// CheckContext refuses a call that violates an enforceable instruction in scope.
//
// Only ConstraintActionDeny is enforced. ConstraintActionRequire ("always use the
// wrapper") cannot be decided from a single call — the absence of the wrapper is not
// proof of intent — and process/style constraints are not about calls at all; both are
// rendered every turn instead, which is where they can actually influence planning.
func (g *ConstraintGuard) CheckContext(ctx context.Context, command string, args []string, body string) CommandGuardResult {
	if g == nil || g.Archive == nil {
		return CommandGuardResult{}
	}
	scope := constraintScopeFrom(ctx)
	if scope.SessionTaskID == "" {
		return CommandGuardResult{}
	}
	text := body
	if text == "" {
		text = command + " " + strings.Join(args, " ")
	}
	for _, item := range g.Archive.PinnedFor(scope.SessionTaskID) {
		spec := item.Constraint
		if spec == nil || !spec.Enforceable() || spec.Kind != ConstraintActionDeny {
			continue
		}
		if !specAppliesHere(*spec, scope) {
			continue
		}
		if !spec.MatchText(text) {
			continue
		}
		if userConsentFrom(ctx) {
			log.Printf("[constraint-guard] rule=%q allowed by user authorization in this turn", spec.Pattern)
			return CommandGuardResult{}
		}
		log.Printf("[constraint-guard] BLOCKED tool=%s pattern=%q session=%s", spec.Tool, spec.Pattern, scope.SessionTaskID)
		return CommandGuardResult{Block: true, Message: ConstraintRefusal(*spec)}
	}
	return CommandGuardResult{}
}

// specAppliesHere evaluates the scope against the call's own context.
//
// workspace specs are a path-prefix test against the root the call runs in: "this repo,
// not that one" is exactly a prefix question. A spec whose root is unset is treated as
// session-wide rather than silently global, because an annotation that failed to capture
// the root should not become the widest possible rule.
func specAppliesHere(spec ConstraintSpec, scope ConstraintScopeContext) bool {
	switch spec.Scope {
	case ConstraintScopeGlobal:
		return true
	case ConstraintScopeWorkspace:
		if spec.WorkspaceRoot == "" || scope.WorkspaceRoot == "" {
			return true
		}
		return sameRoot(spec.WorkspaceRoot, scope.WorkspaceRoot)
	default:
		return true
	}
}

func sameRoot(a, b string) bool {
	norm := func(p string) string {
		p = strings.ReplaceAll(p, `\`, "/")
		return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(p)), "/")
	}
	return norm(a) == norm(b)
}

// ConstraintRefusal renders the block, quoting the instruction so a misread is visible.
//
// The quote is the whole point: without it the user sees "blocked by a rule" and cannot
// tell whether the agent misunderstood them or the guard is broken.
func ConstraintRefusal(spec ConstraintSpec) string {
	msg := "Not executed: it conflicts with an instruction you gave earlier — \"" + spec.Quote + "\". "
	if len(spec.Exceptions) > 0 {
		msg += "The instruction has an exception; if this call falls under it, say so explicitly. "
	}
	msg += "If you meant to allow it this time, say so in your message and I will proceed."
	return msg
}
