package chat

import (
	"context"

	"github.com/daybeam/vortex/providers"
)

// The chat path's egress seam.
//
// Why this exists at all: every other outbound prompt path in the product is
// tokenized when the sanitizer switch is on — the sub-agent spawn loop, the
// planner, the loop-brake fallback, role generation, reflection (S4, 2026-12-22).
// The chat foreground was the one that stayed naked, which produced the absurd
// situation that a turn's prompt was *more* exposed than the same prompt once it
// had been handed to a sub-agent: mask first, hand off, and the child is safe
// while the parent already sent the secret.
//
// A func field rather than an injected provider because the decision ("is this
// provider trusted?", "is the switch on?") lives in config the chat package must
// not reach into, and because nil has to mean "behave exactly as before" for
// every existing caller and test.

// egressProvider returns the provider to call for this run and the context to
// call it with.
//
// Failure to resolve is not an error: the unwrapped provider is the pre-existing
// behaviour, and a missing sanitizer must not stop a turn.
func (h *ChatHarness) egressProvider(ctx context.Context) (context.Context, providers.Provider) {
	// Split intentionally: `h == nil || h.Provider == nil` in one condition reads
	// h.Provider on a nil receiver and panics, which is exactly the case a nil
	// harness in a test or a shutdown race produces.
	if h == nil {
		return ctx, nil
	}
	if h.Provider == nil {
		return ctx, h.Provider
	}
	if h.EgressSanitizer == nil {
		return ctx, h.Provider
	}
	wrappedCtx, wrapped := h.EgressSanitizer(ctx, h.Provider, h.runTaskID)
	if wrapped == nil {
		return ctx, h.Provider
	}
	if wrappedCtx == nil {
		wrappedCtx = ctx
	}
	return wrappedCtx, wrapped
}
