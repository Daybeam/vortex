package config

import "strings"

// SanitizerEnabledEffective resolves the tri-state sanitizer switch (2026-12-22).
//
// Default ON. The threat it addresses — a third-party relay reading every prompt —
// is the normal deployment shape for this project, so the safe setting is the
// default one. Three ways to turn it off, in increasing scope:
//
//	VORTEX_SANITIZER_ENABLED=false          (env, wins over config.json)
//	"system": {"sanitizer_enabled": false}  (config.json, hot-reloadable)
//	"system": {"sanitizer_trusted_providers": ["local-ollama"]}  (per provider)
//
// Lives here rather than in types.go only because that file sits at the 1000-line
// size gate; the field itself has to stay inside SystemSettings.
func (s *SystemSettings) SanitizerEnabledEffective() bool {
	if s == nil || s.SanitizerEnabled == nil {
		return true
	}
	return *s.SanitizerEnabled
}

// SanitizerTrusted reports whether providerName is exempt from tokenization.
// Case-insensitive and whitespace-trimmed: the list is operator-edited config, and
// " Ollama " meaning the same provider as "ollama" is not a security decision.
func (s *SystemSettings) SanitizerTrusted(providerName string) bool {
	if s == nil || providerName == "" {
		return false
	}
	for _, name := range s.SanitizerTrustedProviders {
		if strings.EqualFold(strings.TrimSpace(name), providerName) {
			return true
		}
	}
	return false
}
