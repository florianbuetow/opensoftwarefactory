package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRegistryLimitsFromYAML(t *testing.T) {
	for _, tc := range []struct{ body, want string }{
		{"max_name_depth: 2\n", "max_body_bytes is missing"},
		{"max_body_bytes: 8\n", "max_name_depth is missing"},
		{"max_body_bytes: 0\nmax_name_depth: 2\n", "max_body_bytes must be positive"},
		{"max_body_bytes: 8\nmax_name_depth: 2\n", ""},
	} {
		path := filepath.Join(t.TempDir(), "settings.yaml")
		if err := os.WriteFile(path, []byte(tc.body), 0o600); err != nil {
			t.Fatal(err)
		}
		limits, err := loadRegistryConfig(path)
		if tc.want != "" {
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected %q, got %v", tc.want, err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		reg := &registry{registryLimits: limits, prefix: "agents"}
		if !reg.validName("a/b") || reg.validName("a/b/c") {
			t.Fatal("configured name depth not applied")
		}
		resp := httptest.NewRecorder()
		reg.routes().ServeHTTP(resp, httptest.NewRequest(http.MethodPost, "/agents/test", strings.NewReader(`{"files":{}}`)))
		if resp.Code != http.StatusBadRequest || !strings.Contains(resp.Body.String(), "request body too large") {
			t.Fatalf("body limit: %d %s", resp.Code, resp.Body.String())
		}
	}
}
