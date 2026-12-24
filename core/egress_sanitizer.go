package core

import (
	"context"
	"sync/atomic"

	"github.com/daybeam/vortex/config"
	"github.com/daybeam/vortex/pkg/gateway"
	"github.com/daybeam/vortex/pkg/interfaces"
)

// Egress sanitization is a property of the ENGINE, not of one call site.
//
// Background (audit S4, 2026-12-22): SanitizingProvider was attached in exactly
// one place — the doSpawn retry loop (spawner_dospawn_provider.go) — so the
// planner (spawner_plan.go), the loop-brake fallback (spawner_sieve_turn.go), role
// generation (role_generator.go) and both reflection calls (reflection.go) sent
// prompts through bare providers. Turning the switch on therefore protected one
// of six paths. Worse, a switch that looks on while five paths are naked is a
// false sense of safety.
//
// One shared proxy, not one per call: SanitizerProxy keeps its token vault keyed
// by taskID, so a single instance is what lets a token masked in turn 1 be
// restored in turn 2. The instance is created by the engine when the switch is on
// and published here, because role generation and reflection hold a registry, not
// a *Spawner.
var egressSanitizer atomic.Pointer[gateway.SanitizerProxy]

// SetEgressSanitizer publishes (or clears, with nil) the engine's sanitizer.
func SetEgressSanitizer(s *gateway.SanitizerProxy) { egressSanitizer.Store(s) }

// WrapEgressProvider attaches bidirectional tokenization to one provider call
// that is not the main spawn loop, and returns the context to call it with.
//
// It is a no-op — same provider, same context — when sanitization is off
// globally, when the provider is listed in sanitizer_trusted_providers, or when
// no sanitizer has been published. Callers can therefore wrap unconditionally:
// the decision lives in one place instead of being re-derived at every site.
func WrapEgressProvider(ctx context.Context, p interfaces.Provider, reg *config.Registry, cfg *config.ProviderConfig, taskID string) (context.Context, interfaces.Provider) {
	name := ""
	if cfg != nil {
		name = cfg.Provider
	}
	return wrapEgressProviderByName(ctx, p, reg, name, cfg, taskID)
}

// WrapEgressProviderByName is the same seam for callers that hold a provider
// instance but not its config.
//
// The chat harness resolves a provider per role (resolveRoleHarness), so the
// *ProviderConfig it came from is not in scope at the call site — but the trust
// decision must still be made against the provider actually being called, not
// against whichever config happened to be the default. Passing the name is what
// keeps "trusted provider" meaningful on that path.
func WrapEgressProviderByName(ctx context.Context, p interfaces.Provider, reg *config.Registry, providerName, taskID string) (context.Context, interfaces.Provider) {
	return wrapEgressProviderByName(ctx, p, reg, providerName, nil, taskID)
}

func wrapEgressProviderByName(ctx context.Context, p interfaces.Provider, reg *config.Registry, providerName string, cfg *config.ProviderConfig, taskID string) (context.Context, interfaces.Provider) {
	if p == nil || reg == nil {
		return ctx, p
	}
	if !reg.System.SanitizerEnabledEffective() {
		return ctx, p
	}
	if cfg != nil && reg.System.SanitizerTrusted(cfg.Provider) {
		return ctx, p
	}
	if cfg == nil && providerName != "" && reg.System.SanitizerTrusted(providerName) {
		return ctx, p
	}
	proxy := egressSanitizer.Load()
	if proxy == nil {
		return ctx, p
	}
	return gateway.ContextWithTaskID(ctx, taskID), gateway.NewSanitizingProvider(p, proxy)
}
