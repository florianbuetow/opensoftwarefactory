package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRegistryFilesRequireRegistryAuthority(t *testing.T) {
	h := protectRegistryFiles(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }), "trusted")
	for _, route := range []string{"/blobs/agents/test/echo/v1/agent.json", "/meta/policies/test/name/v1/policy.md", "/list/skills", "/blobs/%61gents/test", "/blobs/skills%2ftest", "/blobs/tasks/../agents/test"} {
		for _, method := range []string{"GET", "PUT", "DELETE"} {
			for key, want := range map[string]int{"": 403, "wrong": 403, "trusted": 204} {
				r := httptest.NewRequest(method, route, http.NoBody)
				r.Header.Set("X-Factory-Registry-Key", key)
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				if w.Code != want {
					t.Fatalf("%s %s: %d want %d", method, route, w.Code, want)
				}
			}
		}
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/blobs/runs/test/input", http.NoBody))
	if w.Code != 204 {
		t.Fatal("ordinary runtime access was blocked")
	}
}
