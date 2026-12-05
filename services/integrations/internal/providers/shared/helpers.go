// Package shared provides common mention parsing, HMAC verification, and URL validation helpers for providers.
package shared

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"
)

import "opensoftwarefactory/integrations/internal/transport"

// ContainsMention checks if handle appears outside Markdown fenced code blocks on word boundaries.
func ContainsMention(text, handle string) bool {
	handle = strings.ToLower(strings.TrimSpace(handle))
	if handle == "" || text == "" {
		return false
	}
	stripped := stripCodeFences(text)
	lower := strings.ToLower(stripped)
	offset := 0
	for {
		idx := strings.Index(lower[offset:], handle)
		if idx < 0 {
			return false
		}
		start := offset + idx
		end := start + len(handle)
		prevOK := start == 0 || !isMentionWordChar(lower[start-1])
		nextOK := end == len(lower) || !isMentionWordChar(lower[end])
		if prevOK && nextOK {
			return true
		}
		offset = start + len(handle)
	}
}

func stripCodeFences(text string) string {
	lines := strings.Split(text, "\n")
	var out strings.Builder
	inFence := false
	for _, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			inFence = !inFence
			continue
		}
		if !inFence {
			out.WriteString(line)
			out.WriteByte('\n')
		}
	}
	return out.String()
}

func isMentionWordChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '_' || b == '-' || b == '/'
}

// VerifyHMACSHA256Hex validates a hex HMAC-SHA256 signature (accepting optional "sha256=" prefix).
func VerifyHMACSHA256Hex(secret string, payload []byte, signature string) bool {
	secret = strings.TrimSpace(secret)
	if secret == "" {
		return false
	}
	sigHex := strings.TrimSpace(signature)
	sigHex = strings.TrimPrefix(sigHex, "sha256=")
	sigHex = strings.TrimPrefix(sigHex, "v0=")
	if sigHex == "" {
		return false
	}
	got, err := hex.DecodeString(sigHex)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	if _, writeErr := mac.Write(payload); writeErr != nil {
		return false
	}
	want := mac.Sum(nil)
	return hmac.Equal(got, want)
}

// ResolveHTTPURL returns override when non-empty (after validation) or fallback.
func ResolveHTTPURL(override, fallback string) (string, error) {
	chosen := strings.TrimSpace(override)
	if chosen == "" {
		chosen = strings.TrimSpace(fallback)
	}
	chosen = strings.TrimRight(chosen, "/")
	if _, err := transport.ValidateHTTPURL(chosen); err != nil {
		return "", err
	}
	return chosen, nil
}

// ParseTimestamp parses RFC3339 / RFC3339Nano timestamps with fallback.
func ParseTimestamp(raw string, fallback time.Time) time.Time {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return fallback
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05.000-0700", "2006-01-02T15:04:05.000Z0700"} {
		if ts, err := time.Parse(layout, trimmed); err == nil {
			return ts.UTC()
		}
	}
	return fallback
}
