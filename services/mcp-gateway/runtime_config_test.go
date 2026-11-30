package main

import (
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeRuntimeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadRuntimeConfig(t *testing.T) {
	raw, err := loadRuntimeConfig("../../infra/kubernetes/base/mcp-gateway/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := raw.resolve()
	if err != nil {
		t.Fatal(err)
	}
	if resolved.MaxStdioMessageBytes != 16<<20 || resolved.MaxResponseBytes != 16<<20 {
		t.Fatalf("limits = %+v", resolved)
	}

	for _, test := range []struct {
		name       string
		body       string
		missingKey string
	}{
		{"missing limits", "{}\n", "limits.max_stdio_message_bytes"},
		{"missing stdio limit", "limits:\n  max_response_bytes: 10\n", "limits.max_stdio_message_bytes"},
		{"missing response limit", "limits:\n  max_stdio_message_bytes: 10\n", "limits.max_response_bytes"},
		{"zero stdio limit", "limits:\n  max_stdio_message_bytes: 0\n  max_response_bytes: 10\n", ""},
		{"zero response limit", "limits:\n  max_stdio_message_bytes: 10\n  max_response_bytes: 0\n", ""},
		{"overflowing response limit", fmt.Sprintf("limits:\n  max_stdio_message_bytes: 10\n  max_response_bytes: %d\n", math.MaxInt), ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			raw, err := loadRuntimeConfig(writeRuntimeConfig(t, test.body))
			if err != nil {
				t.Fatal(err)
			}
			if _, err = raw.resolve(); err == nil {
				t.Fatal("resolve unexpectedly succeeded")
			} else if test.missingKey != "" && !strings.Contains(err.Error(), test.missingKey) {
				t.Fatalf("error %q does not name %s", err, test.missingKey)
			}
		})
	}

	for _, body := range []string{"", "limits:\n  max_stdio_message_bytes: 10\n  max_response_bytes: 10\n  extra: true\n"} {
		if _, err := loadRuntimeConfig(writeRuntimeConfig(t, body)); err == nil {
			t.Fatal("loadRuntimeConfig unexpectedly succeeded")
		}
	}
}

func TestSmallRuntimeLimits(t *testing.T) {
	if _, err := readBounded(strings.NewReader("12345"), 4); err == nil {
		t.Fatal("readBounded accepted an oversized response")
	}
	if err := streamEvents(strings.NewReader("data: 12345\n\n"), 4, func([]string) error { return nil }); err == nil {
		t.Fatal("streamEvents accepted an oversized response")
	}
	stdio, err := newUpstream(&Connection{Transport: "stdio", Command: os.Args[0]}, resolvedRuntimeConfig{MaxStdioMessageBytes: 4, MaxResponseBytes: 5})
	if err != nil {
		t.Fatal(err)
	}
	u, ok := stdio.(*stdioUpstream)
	if !ok {
		t.Fatalf("expected *stdioUpstream, got %T", stdio)
	}
	if u.maxMessageBytes != 4 || u.maxResponseBytes != 5 {
		t.Fatalf("stdio limits = %d, %d", u.maxMessageBytes, u.maxResponseBytes)
	}
	p := &stdioProcess{owner: u}
	scanner := p.scanner(strings.NewReader("12345\n"))
	if scanner.Scan() || scanner.Err() == nil {
		t.Fatalf("stdio scanner accepted oversized line: %v", scanner.Err())
	}
	response := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"jsonrpc":"2.0","id":1,"result":{}}`))}
	if _, err := readRPCResponse(response, []byte(`1`), 4); err == nil {
		t.Fatal("readRPCResponse accepted an oversized response")
	}
	recorder := httptest.NewRecorder()
	copyErrorResponse(recorder, &http.Response{StatusCode: http.StatusBadGateway, Body: io.NopCloser(strings.NewReader("12345"))}, 4)
	if recorder.Body.String() != "1234" {
		t.Fatalf("copied error body = %q", recorder.Body.String())
	}
}
