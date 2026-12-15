package main

import (
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeBlobConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestBlobConfig(t *testing.T) {
	raw, err := loadBlobConfig("../../infra/kubernetes/base/blobstore/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := raw.resolve()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Limits.MaxObjectBytes != 256<<20 || cfg.Limits.MaxHeaderValueBytes != 256 || cfg.Limits.MaxBatchItems != 200 || cfg.Limits.MaxBatchRequestBytes != 65536 || cfg.Limits.MaxBatchResponseBytes != 16777216 {
		t.Fatalf("limits = %+v", cfg.Limits)
	}
	if cfg.Server.ReadHeaderTimeout != 10*time.Second || cfg.Server.IdleTimeout != 60*time.Second || cfg.Server.ShutdownTimeout != 10*time.Second || cfg.Server.TelemetryShutdownTimeout != 5*time.Second {
		t.Fatalf("server = %+v", cfg.Server)
	}
	validServer := "server:\n  read_header_timeout_seconds: 10\n  idle_timeout_seconds: 60\n  shutdown_timeout_seconds: 10\n  telemetry_shutdown_timeout_seconds: 5\n"
	validBatchLimits := "  max_batch_items: 10\n  max_batch_request_bytes: 1024\n  max_batch_response_bytes: 4096\n"
	validLimits := "limits:\n  max_object_bytes: 10\n  max_header_value_bytes: 10\n" + validBatchLimits
	for _, test := range []struct {
		name, body, missing string
	}{
		{"missing limits", "{}\n", "limits.max_object_bytes"},
		{"missing object size", "limits:\n  max_header_value_bytes: 10\n" + validBatchLimits + validServer, "limits.max_object_bytes"},
		{"missing header size", "limits:\n  max_object_bytes: 10\n" + validBatchLimits + validServer, "limits.max_header_value_bytes"},
		{"missing batch items", "limits:\n  max_object_bytes: 10\n  max_header_value_bytes: 10\n  max_batch_request_bytes: 1024\n  max_batch_response_bytes: 4096\n" + validServer, "limits.max_batch_items"},
		{"missing batch request bytes", "limits:\n  max_object_bytes: 10\n  max_header_value_bytes: 10\n  max_batch_items: 10\n  max_batch_response_bytes: 4096\n" + validServer, "limits.max_batch_request_bytes"},
		{"missing batch response bytes", "limits:\n  max_object_bytes: 10\n  max_header_value_bytes: 10\n  max_batch_items: 10\n  max_batch_request_bytes: 1024\n" + validServer, "limits.max_batch_response_bytes"},
		{"zero object size", "limits:\n  max_object_bytes: 0\n  max_header_value_bytes: 10\n" + validBatchLimits + validServer, ""},
		{"zero header size", "limits:\n  max_object_bytes: 10\n  max_header_value_bytes: 0\n" + validBatchLimits + validServer, ""},
		{"zero batch items", "limits:\n  max_object_bytes: 10\n  max_header_value_bytes: 10\n  max_batch_items: 0\n  max_batch_request_bytes: 1024\n  max_batch_response_bytes: 4096\n" + validServer, ""},
		{"zero batch request bytes", "limits:\n  max_object_bytes: 10\n  max_header_value_bytes: 10\n  max_batch_items: 10\n  max_batch_request_bytes: 0\n  max_batch_response_bytes: 4096\n" + validServer, ""},
		{"zero batch response bytes", "limits:\n  max_object_bytes: 10\n  max_header_value_bytes: 10\n  max_batch_items: 10\n  max_batch_request_bytes: 1024\n  max_batch_response_bytes: 0\n" + validServer, ""},
		{"overflowing object size", fmt.Sprintf("limits:\n  max_object_bytes: %d\n  max_header_value_bytes: 10\n%s%s", int64(math.MaxInt64), validBatchLimits, validServer), ""},
		{"overflowing batch request bytes", fmt.Sprintf("limits:\n  max_object_bytes: 10\n  max_header_value_bytes: 10\n  max_batch_items: 10\n  max_batch_request_bytes: %d\n  max_batch_response_bytes: 4096\n%s", int64(math.MaxInt64), validServer), ""},
		{"overflowing batch response bytes", fmt.Sprintf("limits:\n  max_object_bytes: 10\n  max_header_value_bytes: 10\n  max_batch_items: 10\n  max_batch_request_bytes: 1024\n  max_batch_response_bytes: %d\n%s", int64(math.MaxInt64), validServer), ""},
		{"missing server", validLimits, "server.read_header_timeout_seconds"},
		{"missing idle timeout", validLimits + "server:\n  read_header_timeout_seconds: 10\n  shutdown_timeout_seconds: 10\n  telemetry_shutdown_timeout_seconds: 5\n", "server.idle_timeout_seconds"},
		{"missing shutdown timeout", validLimits + "server:\n  read_header_timeout_seconds: 10\n  idle_timeout_seconds: 60\n  telemetry_shutdown_timeout_seconds: 5\n", "server.shutdown_timeout_seconds"},
		{"missing telemetry shutdown timeout", validLimits + "server:\n  read_header_timeout_seconds: 10\n  idle_timeout_seconds: 60\n  shutdown_timeout_seconds: 10\n", "server.telemetry_shutdown_timeout_seconds"},
		{"zero read header timeout", validLimits + "server:\n  read_header_timeout_seconds: 0\n  idle_timeout_seconds: 60\n  shutdown_timeout_seconds: 10\n  telemetry_shutdown_timeout_seconds: 5\n", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			raw, err := loadBlobConfig(writeBlobConfig(t, test.body))
			if err != nil {
				t.Fatal(err)
			}
			if _, err = raw.resolve(); err == nil {
				t.Fatal("resolve unexpectedly succeeded")
			} else if test.missing != "" && !strings.Contains(err.Error(), test.missing) {
				t.Fatalf("error %q does not name %s", err, test.missing)
			}
		})
	}
	if _, err := loadBlobConfig(writeBlobConfig(t, "limits:\n  max_object_bytes: 10\n  max_header_value_bytes: 10\n  extra: true\n")); err == nil {
		t.Fatal("unknown field unexpectedly accepted")
	}
}

func TestBlobNondefaultLimits(t *testing.T) {
	handler, err := newHandler(t.TempDir(), slog.New(slog.DiscardHandler), blobLimits{
		MaxObjectBytes:        4,
		MaxHeaderValueBytes:   3,
		MaxBatchItems:         2,
		MaxBatchRequestBytes:  1024,
		MaxBatchResponseBytes: 1024,
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	defer server.Close()
	if response := do(t, http.MethodPut, server.URL+"/blobs/runs/t/output", "12345", nil); response.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized object status = %d", response.StatusCode)
	}
	if response := do(t, http.MethodPut, server.URL+"/blobs/skills/example/v1/file", "12345", nil); response.StatusCode != http.StatusNoContent {
		t.Fatalf("skill object status = %d", response.StatusCode)
	}
	if response := do(t, http.MethodPut, server.URL+"/blobs/runs/t/header", "1", map[string]string{headerCreator: "1234"}); response.StatusCode != http.StatusBadRequest {
		t.Fatalf("oversized header status = %d", response.StatusCode)
	}
}
