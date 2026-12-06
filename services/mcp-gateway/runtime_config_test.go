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
	if resolved != testRuntimeConfig {
		t.Fatalf("resolved = %+v, want %+v", resolved, testRuntimeConfig)
	}

	validBytes, err := os.ReadFile("../../infra/kubernetes/base/mcp-gateway/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	valid := string(validBytes)

	for _, test := range []struct {
		name       string
		body       string
		missingKey string
	}{
		{"missing limits", "{}\n", "limits.max_stdio_message_bytes"},
		{"missing stdio limit", "limits:\n  max_response_bytes: 10\n", "limits.max_stdio_message_bytes"},
		{"missing response limit", "limits:\n  max_stdio_message_bytes: 10\n", "limits.max_response_bytes"},
		{"zero stdio limit", strings.Replace(valid, "max_stdio_message_bytes: 16777216", "max_stdio_message_bytes: 0", 1), ""},
		{"zero response limit", strings.Replace(valid, "max_response_bytes: 16777216", "max_response_bytes: 0", 1), ""},
		{"overflowing response limit", strings.Replace(valid, "max_response_bytes: 16777216", fmt.Sprintf("max_response_bytes: %d", math.MaxInt), 1), ""},
		{"missing request body limit", strings.Replace(valid, "  max_request_body_bytes: 1048576\n", "", 1), "limits.max_request_body_bytes"},
		{"missing blob limit", strings.Replace(valid, "  max_blob_bytes: 2097152\n", "", 1), "limits.max_blob_bytes"},
		{"missing read header timeout", strings.Replace(valid, "  server_read_header_seconds: 10\n", "", 1), "timeouts.server_read_header_seconds"},
		{"missing idle timeout", strings.Replace(valid, "  server_idle_seconds: 60\n", "", 1), "timeouts.server_idle_seconds"},
		{"missing shutdown timeout", strings.Replace(valid, "  server_shutdown_seconds: 10\n", "", 1), "timeouts.server_shutdown_seconds"},
		{"missing telemetry shutdown timeout", strings.Replace(valid, "  telemetry_shutdown_seconds: 5\n", "", 1), "timeouts.telemetry_shutdown_seconds"},
		{"missing blobstore timeout", strings.Replace(valid, "  blobstore_seconds: 10\n", "", 1), "timeouts.blobstore_seconds"},
		{"missing startup wait timeout", strings.Replace(valid, "  startup_wait_seconds: 120\n", "", 1), "timeouts.startup_wait_seconds"},
		{"missing startup retry interval", strings.Replace(valid, "  startup_retry_interval_seconds: 1\n", "", 1), "timeouts.startup_retry_interval_seconds"},
		{"missing request timeout", strings.Replace(valid, "  request_seconds: 120\n", "", 1), "timeouts.request_seconds"},
		{"missing upstream control timeout", strings.Replace(valid, "  upstream_control_seconds: 10\n", "", 1), "timeouts.upstream_control_seconds"},
		{"missing session cleanup timeout", strings.Replace(valid, "  session_cleanup_seconds: 2\n", "", 1), "timeouts.session_cleanup_seconds"},
		{"missing stdio cancel timeout", strings.Replace(valid, "  stdio_cancel_seconds: 0.1\n", "", 1), "timeouts.stdio_cancel_seconds"},
		{"zero stdio cancel timeout", strings.Replace(valid, "stdio_cancel_seconds: 0.1", "stdio_cancel_seconds: 0", 1), ""},
		{"missing stdio stop timeout", strings.Replace(valid, "  stdio_stop_seconds: 2\n", "", 1), "timeouts.stdio_stop_seconds"},
		{"zero stdio stop timeout", strings.Replace(valid, "stdio_stop_seconds: 2", "stdio_stop_seconds: 0", 1), ""},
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

	for _, body := range []string{"", valid + "extra: true\n"} {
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
	stdio, err := newUpstream(&Connection{Transport: "stdio", Command: os.Args[0]}, &resolvedRuntimeConfig{MaxStdioMessageBytes: 4, MaxResponseBytes: 5})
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
