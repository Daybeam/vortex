package redact

import (
	"log"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
)

type egressPattern struct {
	name        string
	pattern     *regexp.Regexp
	replacement string
}

var defaultEgressPatterns = []egressPattern{
	{"openai_key", regexp.MustCompile(`sk-[a-zA-Z0-9]{20,}`), "sk-[REDACTED]"},
	{"aws_key", regexp.MustCompile(`AKIA[0-9A-Z]{16}`), "AKIA[REDACTED]"},
	{"private_key", regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z ]*PRIVATE KEY-----`), "[PRIVATE KEY REDACTED]"},
	{"bearer_token", regexp.MustCompile(`Bearer\s+[A-Za-z0-9._\-]{20,}`), "Bearer [REDACTED]"},
	{"jwt", regexp.MustCompile(`eyJ[a-zA-Z0-9_-]{10,}\.[a-zA-Z0-9_-]{10,}\.[a-zA-Z0-9_-]{10,}`), "[JWT REDACTED]"},
	{"email", regexp.MustCompile(`[a-zA-Z0-9._%+-]+@[a-zA-Z0-9.-]+\.[a-zA-Z]{2,}`), "[EMAIL REDACTED]"},
	{"phone_cn", regexp.MustCompile(`1[3-9]\d{9}`), "[PHONE REDACTED]"},
	{"secret_kv", regexp.MustCompile(`(?i)(api_key|apikey|password|secret|token|credential)["']?\s*[:=]\s*["']?([a-zA-Z0-9_\-\.]{8,})["']?`), "[SECRET REDACTED]"},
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
		text = p.pattern.ReplaceAllString(text, p.replacement)
	}
	return text
}

func RedactEgressWithOwner(text string, currentOwner string) string {
	text = RedactEgress(text)
	if currentOwner == "" {
		return text
	}
	pat := crossTenantPattern()
	for _, m := range pat.FindAllStringSubmatch(text, -1) {
		if len(m) > 1 && m[1] != currentOwner && m[1] != "" {
			text = strings.ReplaceAll(text, m[1], "[OTHER_TENANT:REDACTED]")
		}
	}
	return text
}
