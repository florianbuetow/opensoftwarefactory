package protocol_test

import (
	"strings"
	"testing"
)

import "opensoftwarefactory/function-runner/internal/protocol"

func TestRedactAndTruncate(t *testing.T) {
	raw := "Authorization: Bearer abcdef1234567890 token=mysecretvalue123 /Users/alice/repo/main.go /tmp/osf-fn-build-123/main.go ghp_1234567890abcdef1234567890"
	redacted := protocol.Redact(raw)
	for _, forbidden := range []string{"abcdef1234567890", "mysecretvalue123", "/Users/alice", "osf-fn-build-123", "ghp_1234567890"} {
		if strings.Contains(redacted, forbidden) {
			t.Fatalf("expected %q to be redacted, got %q", forbidden, redacted)
		}
	}
	if !strings.Contains(redacted, "[REDACTED]") || !strings.Contains(redacted, "<host-home>") {
		t.Fatalf("unexpected redacted output: %q", redacted)
	}

	text, trunc, omitted := protocol.Truncate("hello world", 5)
	if text != "hello" || !trunc || omitted != 6 {
		t.Fatalf("unexpected truncate: text=%q trunc=%v omitted=%d", text, trunc, omitted)
	}
	if protocol.Redact("") != "" {
		t.Fatal("expected empty redact")
	}
	text2, trunc2, omitted2 := protocol.Truncate("hi", 10)
	if text2 != "hi" || trunc2 || omitted2 != 0 {
		t.Fatalf("unexpected no-truncate: text=%q trunc=%v omitted=%d", text2, trunc2, omitted2)
	}
}
