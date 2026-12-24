package redact

import (
	"log"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/daybeam/vortex/pkg/redactpatterns"
)

// The credential shapes now live in pkg/redactpatterns so this file and
// pkg/gateway/sanitizer.go cannot drift apart again (S5, 2026-12-22). This file
// keeps only the *stateless* replacement policy, which is what tool results get.
type egressPattern struct {
	name    string
	pattern *regexp.Regexp
	replace string
}

var defaultEgressPatterns = buildEgressPatterns()

func buildEgressPatterns() []egressPattern {
	shared := redactpatterns.All()
	out := make([]egressPattern, 0, len(shared))
	for _, p := range shared {
		out = append(out, egressPattern{name: p.Name, pattern: p.Re, replace: p.Marker})
	}
	return out
}

var egressRedactionDisabled atomic.Bool

func init() {
	if os.Getenv("VORTEX_DISABLE_EGRESS_REDACTION") == "1" {
		egressRedactionDisabled.Store(true)
	}
}

func SetEgressRedactionDisabled(disabled bool) {
	if disabled {
		log.Printf("WARN: egress redaction DISABLED — tool results will NOT be scrubbed before entering LLM context. Do not use with untrusted relay models.")
	}
	egressRedactionDisabled.Store(disabled)
}

var crossTenantPattern = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?:owner|tenant)["\s:]+([a-zA-Z0-9_-]+)`)
})

func RedactEgress(text string) string {
	if egressRedactionDisabled.Load() {
		return text
	}
	for _, p := range defaultEgressPatterns {
		text = p.pattern.ReplaceAllString(text, p.replace)
	}
	return text
}

// RedactEgressWithOwner scrubs other tenants' identifiers out of a tool result.
//
// Fixed 2026-12-22 (S5): this used to be
//
//	text = strings.ReplaceAll(text, m[1], "[OTHER_TENANT:REDACTED]")
//
// which replaces every occurrence of the tenant id ANYWHERE in the text. A tenant
// called "dev" or "acme" therefore mangled ordinary prose — "development" became
// "[OTHER_TENANT:REDACTED]elopment" — corrupting the tool result the model needs
// to read. The replacement now happens inside the matched span only.
func RedactEgressWithOwner(text string, currentOwner string) string {
	text = RedactEgress(text)
	if currentOwner == "" {
		return text
	}
	pat := crossTenantPattern()
	return pat.ReplaceAllStringFunc(text, func(match string) string {
		m := pat.FindStringSubmatch(match)
		if len(m) < 2 || m[1] == "" || m[1] == currentOwner {
			return match
		}
		// Replace within the matched span, first occurrence only: m[1] is the id
		// as it appeared after the keyword, so it is unique inside the span.
		return strings.Replace(match, m[1], "[OTHER_TENANT:REDACTED]", 1)
	})
}
