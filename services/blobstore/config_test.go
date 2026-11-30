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
	limits, err := raw.resolve()
	if err != nil {
		t.Fatal(err)
	}
	if limits.MaxObjectBytes != 256<<20 || limits.MaxHeaderValueBytes != 256 {
		t.Fatalf("limits = %+v", limits)
	}
	for _, test := range []struct {
		name, body, missing string
	}{
		{"missing limits", "{}\n", "limits.max_object_bytes"},
		{"missing object size", "limits:\n  max_header_value_bytes: 10\n", "limits.max_object_bytes"},
		{"missing header size", "limits:\n  max_object_bytes: 10\n", "limits.max_header_value_bytes"},
		{"zero object size", "limits:\n  max_object_bytes: 0\n  max_header_value_bytes: 10\n", ""},
		{"zero header size", "limits:\n  max_object_bytes: 10\n  max_header_value_bytes: 0\n", ""},
		{"overflowing object size", fmt.Sprintf("limits:\n  max_object_bytes: %d\n  max_header_value_bytes: 10\n", int64(math.MaxInt64)), ""},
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
	handler, err := newHandler(t.TempDir(), slog.New(slog.DiscardHandler), blobLimits{MaxObjectBytes: 4, MaxHeaderValueBytes: 3})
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
