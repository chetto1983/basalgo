// Package redact strips credentials from text before it reaches a log line or an error
// message. It is the only pattern table in the repository: add new shapes here.
package redact

import (
	"regexp"
	"strings"
)

// Placeholder replaces every matched credential value.
const Placeholder = "[REDACTED]"

// Order matters: most specific first. `Authorization: Bearer sk-a.b.c` must be taken whole
// by the header pattern, because the narrower sk- charset stops at the first dot.
var patterns = []struct {
	re   *regexp.Regexp
	repl string
}{
	// Whole connection string, host included. rediss is Redis over TLS, pgx5 is the scheme
	// golang-migrate needs.
	{regexp.MustCompile(`(?i)(postgres(?:ql)?|pgx5|mysql|mongodb|rediss?|amqps?)://[^\s"']*`), "${1}://" + Placeholder},
	// user:pass@ in any URL. The user may be empty (scheme://:pass@host).
	{regexp.MustCompile(`(?i)([a-z][a-z0-9+.-]*://)[^/\s:@]*:[^\s@]+@`), "${1}" + Placeholder + "@"},
	{regexp.MustCompile(`(?i)(authorization\s*[:=]\s*)[^\r\n]+`), "${1}" + Placeholder},
	{regexp.MustCompile(`(?i)(bearer\s+)[^\s,;"']+`), "${1}" + Placeholder},
	// API keys: sk-ant-..., then sk-... and sk-or-....
	{regexp.MustCompile(`sk-ant-[A-Za-z0-9_-]{16,}`), Placeholder},
	{regexp.MustCompile(`sk-(?:or-)?[A-Za-z0-9]{16,}`), Placeholder},
	// Payment provider keys and webhook secrets: sk_live_..., rk_test_..., whsec_....
	{regexp.MustCompile(`(?:[sr]k_(?:live|test)|whsec)_[A-Za-z0-9]{16,}`), Placeholder},
	// Our own API keys.
	{regexp.MustCompile(`basalgo_[A-Z2-7]{26}`), Placeholder},
	{regexp.MustCompile(`(AKIA|ASIA|AROA|AIDA|ANPA|ANVA|AIAA)[0-9A-Z]{16}`), Placeholder},
	// JSON fields. The closing quote is optional so that a truncated value is still caught.
	{regexp.MustCompile(`(?i)("(?:password|passwd|pwd|api[_-]?key|token|secret|client[_-]?secret)"\s*:\s*)"[^"]+"?`), `${1}"` + Placeholder + `"`},
	{regexp.MustCompile(`(?i)((?:password|passwd|pwd|api[_-]?key|token|secret|client[_-]?secret)\s*[:=]\s*)"?[^"\s&,;']+`), "${1}" + Placeholder},
}

// String replaces credential-bearing substrings. Text with no credential shape is returned
// unchanged.
func String(message string) string {
	for _, p := range patterns {
		message = p.re.ReplaceAllString(message, p.repl)
	}
	return message
}

// Error returns err's message with credentials removed. The result does not unwrap: the
// original error would carry the secret along.
func Error(err error) string {
	if err == nil {
		return ""
	}
	return strings.TrimSpace(String(err.Error()))
}
