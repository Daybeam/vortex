package core

import (
	"github.com/daybeam/vortex/config"
	"github.com/daybeam/vortex/pkg/gateway"
	"github.com/daybeam/vortex/providers"
)

// installPIIJudge wires System One in as the egress sanitizer's semantic judge.
//
// B3-1: the switch and the gate. Three conditions, all of which must hold, and
// none of which can fail a task:
//
//   - systemone.enable_pii_judge is set (off by default — additive capability);
//   - a System One provider actually exists (no base_url, no judge);
//   - the sanitizer itself is on, because a judge with nothing to mask is a
//     provider call per turn for no protection.
//
// Called from SetSystemOneProvider so a config reload re-evaluates it in both
// directions: enabling installs, disabling clears. A stale judge left installed
// after an operator turned the feature off would keep sending prompt fragments to
// a model they had just disconnected.
//
// Trusted providers need no branch here: a provider in sanitizer_trusted_providers
// never reaches the masking path (WrapEgressProvider returns it unwrapped), so the
// judge is never consulted for it either. The gate is reused, not duplicated.
func installPIIJudge(p *providers.SystemOneProvider, cfg config.SystemOneConfig) {
	if p == nil || !cfg.EnablePIIJudge {
		gateway.SetPIIJudge(nil)
		return
	}
	adapter := providers.NewSystemOneJudgeAdapterFromProvider(p)
	if adapter == nil {
		gateway.SetPIIJudge(nil)
		return
	}
	// Confidence gate: an abstaining scorer (score_threshold set on the provider)
	// returns no verdict for a candidate, and "no verdict" must read as "not
	// sensitive" rather than "sensitive". That is the provider's own filtering;
	// the judge layer keeps the same rule in isSensitiveChoice.
	// Zero-valued config fields fall back to the gateway defaults (120ms budget,
	// 200 candidates, 4096-entry cache). Deliberately not exposed as new keys:
	// the outbound path's budget should not be tunable from a JSON file without
	// the latency data to tune it with.
	gateway.SetPIIJudge(gateway.NewSystemOneJudge(adapter, gateway.SystemOneJudgeConfig{}))
}
