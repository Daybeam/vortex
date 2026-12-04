package featureflags

import (
	"github.com/daybeam/vortex/client"
	"github.com/daybeam/vortex/config"
	"github.com/daybeam/vortex/core/redact"
	"github.com/daybeam/vortex/providers"
)

// Sync pushes Registry.System.FeatureFlags to the package-level atomic flags
// in core, providers, and client. Called at startup and on every config
// hot-reload via OnReload.
//
// This bridges the gap between the config layer (which has the Registry)
// and the core/providers/client packages (which use package-level atomic
// flags because they lack Registry access in their hot paths).
//
// See docs/completed/2026-10-17/ENV_MIGRATION_HOT_RELOAD_DESIGN.md.
func Sync(reg *config.Registry) {
	reg.Mu.RLock()
	ff := reg.System.FeatureFlags
	reg.Mu.RUnlock()
	redact.SetEgressRedactionDisabled(ff.DisableEgressRedaction)
	providers.SetDisableThinking(ff.DisableThinking)
	providers.SetDebugEnabled(ff.Debug)
	client.SetCgroupSandboxDisabled(ff.DisableCgroupSandbox)
}
