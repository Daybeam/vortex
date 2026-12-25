package sessionbudget

import "context"

// Context plumbing for the session ledger.
//
// Kept in its own file to match the shape the plan describes (ledger.go + ctx.go), and
// because the two answer different questions: ledger.go decides who gets a request,
// this file decides whose pool and whose bucket the request belongs to.

type ctxKey struct{}

type ctxValue struct {
	ledger *Ledger
	wake   bool
	role   string
}

// With attaches a ledger, the wake flag and the accounting bucket to a request context.
//
// wake is carried here rather than derived at the provider boundary because only the
// caller knows whether this call belongs to a wake turn, and getting it wrong in the safe
// direction (treating a wake as non-wake) would lock the wake out of its own reserve.
//
// role is carried for the same reason: one provider wrapper serves both the front desk and
// every spawner, so the bucket cannot be fixed when the wrapper is built. It must match
// the harness proxy's attribution buckets or the two ledgers cannot be compared at all.
func With(ctx context.Context, l *Ledger, wake bool, role string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if l == nil && !wake && role == "" {
		return ctx
	}
	return context.WithValue(ctx, ctxKey{}, ctxValue{ledger: l, wake: wake, role: role})
}

// From returns the ledger attached to ctx, if any.
func From(ctx context.Context) (*Ledger, bool) {
	if ctx == nil {
		return nil, false
	}
	v, ok := ctx.Value(ctxKey{}).(ctxValue)
	if !ok || v.ledger == nil {
		return nil, false
	}
	return v.ledger, true
}

// IsWake reports whether this request belongs to a wake turn.
func IsWake(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, ok := ctx.Value(ctxKey{}).(ctxValue)
	return ok && v.wake
}

// Role returns the accounting bucket for this request ("" when unset).
func Role(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, ok := ctx.Value(ctxKey{}).(ctxValue)
	if !ok {
		return ""
	}
	return v.role
}

// Roles the two sides agree on. The proxy's attribution (tools/model_budget_proxy.py)
// distinguishes the stand-alone chat harness from anything carrying a `# Role:` system
// prompt; these names mirror that split so a comparison between the engine ledger and the
// proxy does not need a translation table.
const (
	RoleChatHarness = "chat_harness"
	RoleStep        = "role_step"
)
