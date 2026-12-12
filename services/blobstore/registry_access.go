package main

import (
	"crypto/subtle"
	"net/http"
	"path"
	"strings"
)

const skillNamespace = "skills"

// Registry files are private even when the caller can read workflow artifacts.
func protectRegistryFiles(next http.Handler, key string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		clean := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
		operation, id, _ := strings.Cut(clean, "/")
		namespace, _, _ := strings.Cut(id, "/")
		if operation == "blobs" || operation == "meta" || operation == "list" {
			switch namespace {
			case "agents", "policies", skillNamespace:
				if key == "" || subtle.ConstantTimeCompare([]byte(key), []byte(r.Header.Get("X-Factory-Registry-Key"))) != 1 {
					w.WriteHeader(http.StatusForbidden)
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}
