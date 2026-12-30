// Package redactpatterns is the single source of truth for "what looks like a
// credential or PII".
//
// Why a package instead of a list in each consumer (2026-12-22, S5): the shapes
// existed twice — core/redact/egress_redaction.go (tool results) and
// pkg/gateway/sanitizer.go (prompt egress) — and had already drifted. The gateway
// list gained Google `AIza…` keys, the egress list never did; the egress list
// matched `sk-[a-zA-Z0-9]{20,}`, which silently misses every modern
// `sk-proj-…` / `sk-ant-…` key because of the hyphens. Every one of those gaps is
// a real credential sent to a third party in clear, and each was invisible because
// the two copies were reviewed separately.
//
// Consumers keep their own replacement semantics (the egress scrubber replaces the
// whole match with a fixed marker; the bidirectional sanitizer replaces it with a
// session token and remembers the value), so only the PATTERNS live here.
package redactpatterns

import "regexp"

// Pattern is one credential/PII shape.
//
// Group 1, when the shape has one, is the sensitive value itself (the `secret_kv`
// shape has the key name outside it). Callers that need to redact only the value
// use SubexpIndex rather than replacing the whole match.
type Pattern struct {
	Name string
	Re   *regexp.Regexp
	// Marker is the fixed replacement the stateless scrubber uses. The
	// bidirectional sanitizer ignores it and substitutes a session token.
	Marker string
}

// All returns the shared list, most specific first.
//
// Ordering matters for the stateless scrubber: a broad shape applied before a
// narrow one would consume text the narrow one was meant to describe.
func All() []Pattern {
	return patterns
}

var patterns = []Pattern{
	// ── provider API keys ────────────────────────────────────────────────
	// Modern OpenAI (sk-proj-…) and Anthropic (sk-ant-…) keys contain hyphens;
	// the old `sk-[a-zA-Z0-9]{20,}` matched neither.
	{Name: "provider_api_key", Re: regexp.MustCompile(`sk-[A-Za-z0-9_\-]{20,}`), Marker: "sk-[REDACTED]"},
	{Name: "google_api_key", Re: regexp.MustCompile(`AIza[0-9A-Za-z_\-]{35}`), Marker: "[GOOGLE KEY REDACTED]"},
	{Name: "aws_access_key", Re: regexp.MustCompile(`AKIA[0-9A-Z]{16}`), Marker: "AKIA[REDACTED]"},
	{Name: "aws_temp_key", Re: regexp.MustCompile(`ASIA[0-9A-Z]{16}`), Marker: "ASIA[REDACTED]"},
	{Name: "github_pat", Re: regexp.MustCompile(`github_pat_[A-Za-z0-9_]{22,}`), Marker: "github_pat_[REDACTED]"},
	{Name: "github_token", Re: regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{36,}`), Marker: "gh*_[REDACTED]"},
	{Name: "slack_token", Re: regexp.MustCompile(`xox[baprs]-[A-Za-z0-9\-]{10,}`), Marker: "xox*-[REDACTED]"},
	{Name: "telegram_bot_token", Re: regexp.MustCompile(`\b\d{8,10}:[A-Za-z0-9_\-]{35}\b`), Marker: "[TELEGRAM TOKEN REDACTED]"},

	// ── key material ─────────────────────────────────────────────────────
	{Name: "private_key", Re: regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z ]*PRIVATE KEY-----`), Marker: "[PRIVATE KEY REDACTED]"},

	// ── session credentials ──────────────────────────────────────────────
	{Name: "bearer_token", Re: regexp.MustCompile(`Bearer\s+[A-Za-z0-9._\-]{20,}`), Marker: "Bearer [REDACTED]"},
	{Name: "jwt", Re: regexp.MustCompile(`eyJ[a-zA-Z0-9_-]{10,}\.[a-zA-Z0-9_-]{10,}\.[a-zA-Z0-9_-]{10,}`), Marker: "[JWT REDACTED]"},

	// ── connection strings ───────────────────────────────────────────────
	// user:password@host — the credential is the whole URI userinfo.
	{Name: "db_dsn", Re: regexp.MustCompile(`(?i)(?:postgres|postgresql|mysql|mongodb|redis|amqp)(?:\+srv)?://[^\s:@/]+:[^\s@/]+@[^\s]+`), Marker: "[DSN REDACTED]"},

	// ── generic key=value ────────────────────────────────────────────────
	// Value charset includes base64 (`+`, `/`, `=`) and quotes are allowed on
	// both sides: the old `[a-zA-Z0-9_\-\.]{8,}` stopped at the first `+`, so a
	// base64 secret was only PARTIALLY redacted and its tail stayed in clear.
	// Group 1 is the sensitive value; group 0 is key name + separator + value.
	{Name: "secret_kv", Re: regexp.MustCompile(`(?i)(api_key|apikey|access_key|password|passwd|secret|token|credential)["']?\s*[:=]\s*["']?([A-Za-z0-9_\-\.+/=]{8,})["']?`), Marker: "[SECRET REDACTED]"},

	// ── PII ──────────────────────────────────────────────────────────────
	// Last: these are the shapes most likely to appear in ordinary prose, and
	// they are the ones this list should mask LEAST eagerly (see the docs on
	// sanitizer_trusted_providers — masking them on a local endpoint costs answer
	// quality and buys no privacy).
	{Name: "email", Re: regexp.MustCompile(`[a-zA-Z0-9._%+\-]+@[a-zA-Z0-9.\-]+\.[a-zA-Z]{2,}`), Marker: "[EMAIL REDACTED]"},
	{Name: "phone_cn", Re: regexp.MustCompile(`1[3-9]\d{9}`), Marker: "[PHONE REDACTED]"},
}
