// Package protocol provides redaction and diagnostic helpers shared across function-runner.
package protocol

import (
	"regexp"
	"strings"
)

var (
	bearerPattern = regexp.MustCompile(`(?i)(bearer\s+)[A-Za-z0-9._~+/=-]{8,}`)
	tokenPattern  = regexp.MustCompile(`(?i)\b(token|password|secret|api[_-]?key|authorization)\s*[:=]\s*["']?[^\s"',;}{]{6,}["']?`)
	ghToken       = regexp.MustCompile(`\b(gh[pousr]_[A-Za-z0-9_]{16,}|github_pat_[A-Za-z0-9_]{16,}|sk-[A-Za-z0-9_-]{16,})\b`)
	macPath       = regexp.MustCompile(`/Users/[^/\s:"']+`)
	linuxHomePath = regexp.MustCompile(`/home/[^/\s:"']+`)
	tmpBuildPath  = regexp.MustCompile(`/(?:private/)?(?:var/folders/[^\s:"']+|tmp/osf-fn-[^\s:"']+)`)
)

// Redact removes secrets, tokens, and host machine paths from diagnostic text.
func Redact(s string) string {
	if s == "" {
		return ""
	}
	out := bearerPattern.ReplaceAllString(s, "${1}[REDACTED]")
	out = tokenPattern.ReplaceAllString(out, "${1}=[REDACTED]")
	out = ghToken.ReplaceAllString(out, "[REDACTED]")
	out = tmpBuildPath.ReplaceAllString(out, "<build-workspace>")
	out = macPath.ReplaceAllString(out, "<host-home>")
	out = linuxHomePath.ReplaceAllString(out, "<host-home>")
	return out
}

// Truncate bounds s to maxBytes and returns whether truncation occurred and omitted byte count.
func Truncate(s string, maxBytes int) (text string, truncated bool, omitted int) {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s, false, 0
	}
	omitted = len(s) - maxBytes
	return strings.ToValidUTF8(s[:maxBytes], ""), true, omitted
}
