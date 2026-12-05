package shared

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"testing"
	"time"
)

func TestSharedHelpers(t *testing.T) {
	t.Parallel()
	if !ContainsMention("Hey @factory please run", "@factory") {
		t.Fatal("expected mention match")
	}
	if ContainsMention("```\n@factory\n```", "@factory") {
		t.Fatal("fenced mention must be ignored")
	}
	if ContainsMention("email@factorydev.io", "@factory") {
		t.Fatal("partial token must not match")
	}

	body := []byte(`{"ok":true}`)
	mac := hmac.New(sha256.New, []byte("secret"))
	_, _ = mac.Write(body)
	sig := hex.EncodeToString(mac.Sum(nil))
	if !VerifyHMACSHA256Hex("secret", body, "sha256="+sig) {
		t.Fatal("valid sha256 hmac rejected")
	}
	if VerifyHMACSHA256Hex("secret", body, "bad") {
		t.Fatal("invalid hmac accepted")
	}

	if u, err := ResolveHTTPURL("", "https://example.com/"); err != nil || u != "https://example.com" {
		t.Fatalf("ResolveHTTPURL=%q err=%v", u, err)
	}
	if _, err := ResolveHTTPURL("ftp://bad", "https://example.com"); err == nil {
		t.Fatal("expected ftp URL error")
	}
	fb := time.Unix(100, 0).UTC()
	if got := ParseTimestamp("2026-12-03T10:00:00Z", fb); got.Year() != 2026 {
		t.Fatalf("unexpected parsed time: %v", got)
	}
	if got := ParseTimestamp("bad", fb); !got.Equal(fb) {
		t.Fatalf("expected fallback timestamp")
	}
}
